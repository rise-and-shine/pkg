package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/code19m/errx"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

const (
	testToken = "123456789:AAE-test_secret-token"
	testChat  = int64(-1001234567890)

	answerOK           = `{"ok":true,"result":{"message_id":1}}`
	answerTooLong      = `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`
	answerUnauthorized = `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	answerNotFound     = `{"ok":false,"error_code":404,"description":"Not Found"}`
	answerFlood7s      = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":7}}`
	answerFloodHour    = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":3600}}`

	// unreachable and hanging stand for a Telegram that gives no answer at all.
	unreachable = "unreachable"
	hanging     = "hanging"
)

// call is one request the fake Telegram got.
type call struct {
	method string
	form   url.Values
}

// fakeTelegram answers in place of the network: one answer for each call, the last one for every call after it.
type fakeTelegram struct {
	mu      sync.Mutex
	answers []string
	calls   []call
}

func (f *fakeTelegram) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.calls = append(f.calls, call{method: path.Base(req.URL.Path), form: form})
	answer := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	f.mu.Unlock()

	switch answer {
	case unreachable:
		return nil, errors.New("dial tcp: connection refused")
	case hanging:
		<-req.Context().Done()
		return nil, req.Context().Err()
	default:
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answer))}, nil
	}
}

func (f *fakeTelegram) called(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.ContainsFunc(f.calls, func(c call) bool { return c.method == method })
}

func newTestNotifier(t *testing.T, chatIDs []int64, answers ...string) (*telegramNotifier, *fakeTelegram) {
	t.Helper()

	tn, err := newTelegramNotifier(testToken, chatIDs, 5*time.Second, "production")
	require.NoError(t, err)

	telegram := &fakeTelegram{answers: answers}
	tn.bot.Client.Transport = telegram

	return tn, telegram
}

func TestNewTelegramNotifier_RefusesAnEmptyToken(t *testing.T) {
	_, err := newTelegramNotifier("", []int64{testChat}, time.Second, "production")

	require.ErrorContains(t, err, "telegram_bot_token is empty")
}

func TestTelegramNotifier_TriesAFailedSendOnceMore(t *testing.T) {
	tests := []struct {
		name        string
		answers     []string
		wantCalls   int
		wantSeconds float64
		wantCode    string // empty when the alert got through
	}{
		{
			name:      "a sent alert is sent once",
			answers:   []string{answerOK},
			wantCalls: 1,
		},
		{
			name:        "flood control names the wait",
			answers:     []string{answerFlood7s, answerOK},
			wantCalls:   2,
			wantSeconds: 7,
		},
		{
			name:        "a refusal without a wait is tried again after a moment",
			answers:     []string{answerTooLong, answerOK},
			wantCalls:   2,
			wantSeconds: 3,
		},
		{
			name:        "an unreachable Telegram is tried twice and given up",
			answers:     []string{unreachable},
			wantCalls:   2,
			wantSeconds: 3,
			wantCode:    codeNotDelivered,
		},
		{
			name:        "a hanging Telegram holds each try for the timeout alone",
			answers:     []string{hanging},
			wantCalls:   2,
			wantSeconds: 5 + 3 + 5,
			wantCode:    codeNotDelivered,
		},
		{
			name:      "a wait of an hour is not waited for",
			answers:   []string{answerFloodHour},
			wantCalls: 1,
			wantCode:  codeNotDelivered,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tn, telegram := newTestNotifier(t, []int64{testChat}, tc.answers...)
				start := time.Now()

				err := tn.notify(t.Context(), errorInfo{operation: "GET /x"})

				assert.InDelta(t, tc.wantSeconds, time.Since(start).Seconds(), 0.001)
				assert.Len(t, telegram.calls, tc.wantCalls)
				if tc.wantCode == "" {
					require.NoError(t, err)
					return
				}
				assert.Equal(t, tc.wantCode, errx.GetCode(err))
				assertNoToken(t, err)
			})
		})
	}
}

// One broken chat must not take the mark back: every error would then reach the working chat again.
func TestTelegramNotifier_OneChatOfTwoIsADeliveredAlert(t *testing.T) {
	tn, telegram := newTestNotifier(t, []int64{1, 2}, answerFloodHour, answerOK)

	err := tn.notify(t.Context(), errorInfo{operation: "GET /x"})

	require.ErrorContains(t, err, "chat 1")
	assert.NotEqual(t, codeNotDelivered, errx.GetCode(err))
	assert.Equal(t, "2", telegram.calls[1].form.Get("chat_id"), "the second chat still gets the alert")
}

func TestTelegramNotifier_Check(t *testing.T) {
	tests := []struct {
		name     string
		answer   string
		wantCode string // empty when the token is good
	}{
		{name: "a good token", answer: `{"ok":true,"result":{"id":1}}`},
		{name: "a revoked token is refused", answer: answerUnauthorized, wantCode: codeBotRefused},
		{name: "a malformed token is refused", answer: answerNotFound, wantCode: codeBotRefused},
		{name: "an unreachable Telegram says nothing of the token", answer: unreachable, wantCode: errx.DefaultCode},
		{name: "a failing Telegram says nothing of the token", answer: answerFlood7s, wantCode: errx.DefaultCode},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tn, _ := newTestNotifier(t, nil, tc.answer)

			err := tn.check()

			if tc.wantCode == "" {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tc.wantCode, errx.GetCode(err))
			assertNoToken(t, err)
		})
	}
}

func TestBuildBody_ReadsAsBefore(t *testing.T) {
	body := buildBody(errorInfo{
		code:             "INTERNAL_ERROR",
		message:          "dial <db>:\nrefused",
		service:          "example",
		operation:        "GET /api/v1/x",
		details:          map[string]string{"trace_id": "abc123", "error_trace": "List<a> & b\nc", "actor_id": ""},
		frequency:        3,
		frequencyMinutes: 30,
	}, "production", getTelegramFormats())

	assert.Equal(t, "<b>🔍 Environment:</b> production\n"+
		"<b>🛠️ Service:</b> example\n"+
		"<b>🔄 Operation:</b> GET /api/v1/x\n"+
		"<b>🏷️ Code:</b> INTERNAL_ERROR\n"+
		"<b>💬 Message:</b> dial &lt;db&gt;:\\nrefused\n"+
		"\n<b>📋 <i>Additional details</i></b>\n"+
		"<i>trace_id</i>: <code>abc123</code>\n"+
		"<i>error_trace</i>: <code>List&lt;a&gt; &amp; b\nc</code>\n"+
		"\n<b>📊 Frequency:</b> 3 in last 30 minutes", body)
}

func TestBuildBody_FitsOneMessage(t *testing.T) {
	texts := map[string]string{
		"latin":         strings.Repeat("a", 10_000),
		"cyrillic":      strings.Repeat("ы", 10_000),
		"markup":        strings.Repeat(`<"&">`, 2_000),
		"invalid utf-8": strings.Repeat("\xd1", 10_000),
	}

	for name, long := range texts {
		t.Run(name, func(t *testing.T) {
			for _, f := range []bodyFormats{getTelegramFormats(), getDiscordFormats()} {
				alerts := map[string]errorInfo{
					"a long error": {
						operation: "GET /x", message: long, frequency: 1, frequencyMinutes: 30,
						details: map[string]string{"error_trace": long, "trace_id": "abc123", "z": long, "y": long},
					},
					"every field long": {
						code: long, message: long, service: long, operation: long, frequency: 1, frequencyMinutes: 30,
						details: map[string]string{"error_trace": long},
					},
				}

				for which, alert := range alerts {
					text := f.title + "\n" + buildBody(alert, "production", f)

					assert.LessOrEqual(t, utf8.RuneCountInString(text), f.maxLen, which)
					assert.True(t, utf8.ValidString(text), which)
					assert.Contains(t, text, "in last 30 minutes", which)
				}

				assert.Contains(t, buildBody(alerts["a long error"], "production", f), "abc123",
					"the trace ID outlives the long details")
			}

			// Without its whole tags and entities nothing is left that Telegram would fail to parse.
			text := buildBody(errorInfo{message: long, details: map[string]string{"t": long}}, "", getTelegramFormats())
			rest := regexp.MustCompile(`</?(b|i|code)>|&(lt|gt|amp|#34);`).ReplaceAllString(text, "")
			assert.NotRegexp(t, "[<>&]", rest)
			assert.Equal(t, strings.Count(text, "<code>"), strings.Count(text, "</code>"))
		})
	}
}

// SetGlobal runs once in a process, so its two answers are one test. The database is down, not Telegram.
func TestSetGlobal_NamesTheRealFailure(t *testing.T) {
	db := openDB(t, "postgres://postgres@127.0.0.1:1/none?sslmode=disable")

	err := SetGlobal(Config{Provider: providerTelegram, Schema: "alert"}, db)
	require.ErrorContains(t, err, "failed to initialize global alert provider")

	err = SetGlobal(Config{Provider: provideNoop}, nil)
	require.ErrorContains(t, err, "can only be called once")
}

// A panic in a goroutine of its own would end the process that only wanted to announce an error.
func TestAlertProvider_APanicStaysInTheBackground(t *testing.T) {
	broken := &alertProvider{} // no store and no notifier

	assert.NotPanics(t, func() { broken.processAlert(t.Context(), errorRecord{}) })
	assert.NotPanics(t, broken.checkNotifier)
}

func TestAlertProvider_CountsARefusedToken(t *testing.T) {
	tests := []struct {
		name      string
		answer    string
		wantCalls int
	}{
		{name: "a refused token is a failure", answer: answerUnauthorized, wantCalls: 1},
		{name: "an unreachable Telegram is not", answer: unreachable, wantCalls: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tn, _ := newTestNotifier(t, nil, tc.answer)
			calls := 0

			(&alertProvider{notifier: tn, onFailure: func(error) { calls++ }}).checkNotifier()

			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestAlertProvider_AFailedSendTakesItsMarkBack(t *testing.T) {
	db, schema := openTestDB(t)

	s, err := newStore(db, schema)
	require.NoError(t, err)

	tn, telegram := newTestNotifier(t, []int64{testChat}, answerFloodHour, answerOK)
	failures := 0
	ap := &alertProvider{
		cfg:       Config{CooldownMinutes: 30},
		store:     s,
		notifier:  tn,
		onFailure: func(error) { failures++ },
	}

	// Each error is announced, or not, before the next one is stored.
	announce := func() errorRecord {
		rec := errorRecord{
			ID: uuid.NewString(), Code: "X", Service: "example", Operation: "GET /x",
			Details: map[string]string{}, CreatedAt: time.Now(),
		}
		require.NoError(t, s.add(t.Context(), rec))
		ap.processAlert(t.Context(), rec)

		require.NoError(t, db.NewRaw("SELECT alerted FROM ? WHERE id = ?", bun.Safe(s.table), rec.ID).
			Scan(t.Context(), &rec.Alerted))
		return rec
	}

	assert.False(t, announce().Alerted, "Telegram refused the first error, so nobody heard of it")
	assert.Equal(t, 1, failures)
	assert.True(t, announce().Alerted, "the next error of the operation is announced, inside the cooldown too")
	assert.False(t, announce().Alerted, "an announced operation then keeps its cooldown")
	assert.Len(t, telegram.calls, 2)
	assert.Equal(t, 1, failures, "a cooldown is no failure")
}

// The caller's start must not depend on a chat: the only call at the start hangs, and nothing waits for it.
func TestNewProvider_DoesNotWaitForTelegram(t *testing.T) {
	db, schema := openTestDB(t)

	telegram := &fakeTelegram{answers: []string{hanging}}
	network := http.DefaultTransport
	http.DefaultTransport = telegram                      //nolint:reassign // the client under test takes the process's own transport
	t.Cleanup(func() { http.DefaultTransport = network }) //nolint:reassign // puts it back

	provider, err := NewProvider(Config{
		Provider:         providerTelegram,
		TelegramBotToken: testToken,
		SendTimeout:      time.Hour,
		Schema:           schema,
	}, db)
	require.NoError(t, err)

	require.NoError(t, provider.SendError(t.Context(), "X", "x", "GET /x", nil))
	assert.Eventually(t, func() bool { return telegram.called("getMe") }, 10*time.Second, time.Millisecond,
		"the token is still checked, in the background")
}

// openTestDB opens the PostgreSQL database the taskmill tests use too — README, Testing — and names a schema of the
// test's own in it. Without a database the test is skipped.
func openTestDB(t *testing.T) (*bun.DB, string) {
	t.Helper()

	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is not set; this test needs a PostgreSQL database")
	}

	db := openDB(t, dsn)
	schema := "alert_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := context.WithoutCancel(t.Context()) // the test's own is over by its cleanup
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	return db, schema
}

func openDB(t *testing.T, dsn string) *bun.DB {
	t.Helper()

	sqldb, err := sql.Open("pgx", dsn)
	require.NoError(t, err)

	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })

	return db
}

// assertNoToken reads what the logger writes of an error: its text and its details.
func assertNoToken(t *testing.T, err error) {
	t.Helper()

	details, marshalErr := json.Marshal(errx.AsErrorX(err).Details())
	require.NoError(t, marshalErr)

	assert.NotContains(t, err.Error()+string(details), testToken)
}
