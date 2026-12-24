package alert

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/code19m/errx"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api"
	"github.com/nikoksr/notify"
	"github.com/nikoksr/notify/service/discord"
)

const (
	// codeNotDelivered marks a failed notify that reached no receiver at all.
	codeNotDelivered = "ALERT_NOT_DELIVERED"

	// codeBotRefused marks a bot token the channel does not accept.
	codeBotRefused = "ALERT_BOT_REFUSED"
)

type notifier interface {
	// notify sends the alert to every receiver.
	// It fails with codeNotDelivered when none of them got it.
	notify(ctx context.Context, e errorInfo) error

	// check asks the channel whether it accepts the bot token.
	// It fails with codeBotRefused when the channel answers that it does not.
	check() error
}

func newNotifier(cfg Config) (notifier, error) {
	env := os.Getenv("ENVIRONMENT")

	switch cfg.Provider {
	case providerDiscord:
		return newDiscordNotifier(cfg.DiscordBotToken, cfg.DiscordChannelIDs, env)
	case providerTelegram:
		return newTelegramNotifier(cfg.TelegramBotToken, cfg.TelegramChatIDs, cfg.SendTimeout, env)
	default:
		return nil, errx.New("invalid alert provider: " + cfg.Provider)
	}
}

// --- Message formatting ---

const (
	// maxDetailLen is the most characters one detail takes in a message.
	maxDetailLen = 1000

	// cutMark ends a value that was cut.
	cutMark = "..."
)

// bodyFormats defines format strings for building notification messages.
type bodyFormats struct {
	title        string
	maxLen       int // the most characters the channel accepts in one message
	escape       func(string) string
	escapeDetail func(string) string // for a detail's value, which is set as code
	fieldFmt     string              // format for header fields: takes label and value
	detailHeader string              // separator before details section
	detailFmt    string              // format for each detail entry: takes key and value
	freqFmt      string              // format for frequency line: takes count and minutes
}

func getDiscordFormats() bodyFormats {
	return bodyFormats{
		title:        "**❗ Error Alert**\n",
		maxLen:       2000,
		escape:       escapeMarkdown,
		escapeDetail: func(in string) string { return in },
		fieldFmt:     "**%s:** %s\n",
		detailHeader: "\n**📋 _Additional details_**\n",
		detailFmt:    "_%s_: ```%s```",
		freqFmt:      "\n**📊 Frequency:** %d in last %d minutes",
	}
}

func getTelegramFormats() bodyFormats {
	return bodyFormats{
		title:        "<b>❗ Error Alert</b>\n",
		maxLen:       4096,
		escape:       escapeHTML,
		escapeDetail: html.EscapeString,
		fieldFmt:     "<b>%s:</b> %s\n",
		detailHeader: "\n<b>📋 <i>Additional details</i></b>\n",
		detailFmt:    "<i>%s</i>: <code>%s</code>\n",
		freqFmt:      "\n<b>📊 Frequency:</b> %d in last %d minutes",
	}
}

// bodyBuilder writes a notification body that never grows past the length its channel accepts: a longer message
// is refused. It counts the characters it writes, markup included, so it never counts fewer than the channel does.
type bodyBuilder struct {
	text strings.Builder
	left int
}

// line writes one labelled value. The value takes at most maxLen characters, and no more than are left.
// A line whose value has no room at all is left out.
func (b *bodyBuilder) line(format, label, value string, maxLen int, escape func(string) string) {
	maxLen = min(maxLen, b.left-utf8.RuneCountInString(fmt.Sprintf(format, label, cutMark)))
	if maxLen <= 0 {
		return
	}

	line := fmt.Sprintf(format, label, escapeAndCut(value, maxLen, escape))
	b.text.WriteString(line)
	b.left -= utf8.RuneCountInString(line)
}

// escapeAndCut escapes the value and keeps its first maxLen characters.
// A cut never splits a character or its escape: the channel refuses a message with half of either.
func escapeAndCut(value string, maxLen int, escape func(string) string) string {
	var out strings.Builder

	for _, char := range value {
		escaped := escape(string(char))

		maxLen -= utf8.RuneCountInString(escaped)
		if maxLen < 0 {
			return out.String() + cutMark
		}
		out.WriteString(escaped)
	}

	return out.String()
}

func buildBody(e errorInfo, environment string, f bodyFormats) string {
	frequency := ""
	if e.frequency > 0 {
		frequency = fmt.Sprintf(f.freqFmt, e.frequency, e.frequencyMinutes)
	}

	body := &bodyBuilder{left: f.maxLen - utf8.RuneCountInString(f.title+"\n"+f.detailHeader+frequency)}

	// One header field takes at most half, so that a long error message leaves room for the details.
	maxFieldLen := f.maxLen / 2 //nolint:mnd // a half

	body.line(f.fieldFmt, "🔍 Environment", environment, maxFieldLen, f.escape)
	body.line(f.fieldFmt, "🛠️ Service", e.service, maxFieldLen, f.escape)
	body.line(f.fieldFmt, "🔄 Operation", e.operation, maxFieldLen, f.escape)
	body.line(f.fieldFmt, "🏷️ Code", e.code, maxFieldLen, f.escape)
	body.line(f.fieldFmt, "💬 Message", e.message, maxFieldLen, f.escape)

	body.text.WriteString(f.detailHeader)

	// The short details go first, so that a long one never pushes out the trace ID.
	keys := slices.SortedFunc(maps.Keys(e.details), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(e.details[a]), len(e.details[b])), cmp.Compare(a, b))
	})
	for _, key := range keys {
		if e.details[key] != "" {
			body.line(f.detailFmt, f.escape(key), e.details[key], maxDetailLen, f.escapeDetail)
		}
	}

	return body.text.String() + frequency
}

// --- Discord ---

type discordNotifier struct {
	n           notify.Notifier
	environment string
}

func newDiscordNotifier(token string, channelIDs []string, environment string) (*discordNotifier, error) {
	d := discord.New()
	if err := d.AuthenticateWithBotToken(token); err != nil {
		return nil, errx.Wrap(err)
	}
	d.AddReceivers(channelIDs...)

	n := notify.New()
	n.UseServices(d)

	return &discordNotifier{
		n:           n,
		environment: environment,
	}, nil
}

func (dn *discordNotifier) notify(ctx context.Context, e errorInfo) error {
	f := getDiscordFormats()

	if err := dn.n.Send(ctx, f.title, buildBody(e, dn.environment, f)); err != nil {
		return errx.Wrap(err)
	}

	return nil
}

// check has nothing to say: Discord names a wrong token at the first send.
func (dn *discordNotifier) check() error {
	return nil
}

// --- Telegram ---

const (
	// retryWait is the wait before the second try when Telegram names none.
	retryWait = 3 * time.Second

	// maxRetryWait is the longest wait Telegram may ask for. Past it the alert is given up.
	maxRetryWait = time.Minute
)

type telegramNotifier struct {
	bot         *tgbotapi.BotAPI
	chatIDs     []int64
	environment string
}

// newTelegramNotifier builds the bot's client without tgbotapi.NewBotAPI, which calls Telegram
// and fails when Telegram does not answer. Only check calls it to ask about the token.
func newTelegramNotifier(
	token string,
	chatIDs []int64,
	timeout time.Duration,
	environment string,
) (*telegramNotifier, error) {
	if token == "" {
		return nil, errx.New("telegram_bot_token is empty")
	}

	return &telegramNotifier{
		bot:         &tgbotapi.BotAPI{Token: token, Client: &http.Client{Timeout: timeout}},
		chatIDs:     chatIDs,
		environment: environment,
	}, nil
}

func (tn *telegramNotifier) notify(ctx context.Context, e errorInfo) error {
	f := getTelegramFormats()
	text := f.title + "\n" + buildBody(e, tn.environment, f)

	var failures []error
	for _, chatID := range tn.chatIDs {
		if err := tn.send(ctx, chatID, text); err != nil {
			failures = append(failures, fmt.Errorf("chat %d: %w", chatID, err))
		}
	}

	switch len(failures) {
	case 0:
		return nil
	case len(tn.chatIDs):
		return errx.Wrap(errors.Join(failures...), errx.WithCode(codeNotDelivered))
	default:
		return errx.Wrap(errors.Join(failures...))
	}
}

func (tn *telegramNotifier) check() error {
	resp, err := tn.bot.MakeRequest("getMe", nil)
	if err == nil {
		return nil
	}

	if resp.ErrorCode == http.StatusUnauthorized || resp.ErrorCode == http.StatusNotFound {
		return errx.New(
			"telegram refuses telegram_bot_token: no alert goes out until it is corrected",
			errx.WithCode(codeBotRefused),
			errx.WithDetails(errx.D{"telegram_answer": err.Error()}),
		)
	}

	return errx.New("telegram_bot_token was not checked: " + withoutAddress(err).Error())
}

// send posts the text to one chat. A failed send is tried once more, after the wait Telegram asks for.
func (tn *telegramNotifier) send(ctx context.Context, chatID int64, text string) error {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = tgbotapi.ModeHTML

	_, err := tn.bot.Send(msg)
	if err == nil {
		return nil
	}

	wait := retryWait

	var refusal tgbotapi.Error
	if errors.As(err, &refusal) && refusal.RetryAfter > 0 {
		wait = time.Duration(refusal.RetryAfter) * time.Second
	}
	if wait > maxRetryWait {
		return withoutAddress(err)
	}

	select {
	case <-ctx.Done():
		return withoutAddress(err)
	case <-time.After(wait):
	}

	_, err = tn.bot.Send(msg)

	return withoutAddress(err)
}

// withoutAddress leaves the address of a failed call out of its error: the bot token is a part of it.
func withoutAddress(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}

	return err
}

// --- Escape utilities ---

func escapeMarkdown(in string) string {
	replacer := strings.NewReplacer(
		"*", "\\*",
		"_", "\\_",
		"`", "\\`",
		"~", "\\~",
		"|", "\\|",
	)
	return replacer.Replace(replaceNewlines(in))
}

func escapeHTML(in string) string {
	return html.EscapeString(replaceNewlines(in))
}

func replaceNewlines(in string) string {
	return strings.ReplaceAll(in, "\n", "\\n")
}
