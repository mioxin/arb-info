package telegram

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
)

// Kind is the class of a failed Bot API call, which decides what the
// notifier does next (docs/decisions/notifier.md, "Delivery state
// machine").
type Kind int

const (
	// Unknown: the request may have reached Telegram and the outcome is
	// not known (an error after the request was written, a 5xx, an
	// unparsable body). A send of this kind is never repeated.
	Unknown Kind = iota
	// Retry: nothing reached Telegram (the request was not written).
	Retry
	// RetryAfter: Telegram asked to wait (429 with retry_after).
	RetryAfter
	// Halt: the token is revoked or wrong (401, 404).
	Halt
	// Forbidden: the bot was blocked by the user or removed from the chat
	// (403).
	Forbidden
	// Rejected: another 4xx answer (bad request, not enough rights, chat
	// not found).
	Rejected
)

var kindNames = [...]string{Unknown: "unknown", Retry: "retry", RetryAfter: "retry_after", Halt: "halt",
	Forbidden: "forbidden", Rejected: "rejected"}

func (k Kind) String() string { return kindNames[k] }

// Error is a classified Bot API failure. Its message carries the method,
// the class and Telegram's description, never the token, a URL or a
// request or response body.
type Error struct {
	Kind       Kind
	Method     string
	Status     int
	RetryAfter time.Duration
	// Description is Telegram's description, sanitized and truncated.
	Description string
}

func (e *Error) Error() string {
	if e.Description == "" {
		return fmt.Sprintf("telegram %s: %s", e.Method, e.Kind)
	}
	return fmt.Sprintf("telegram %s: %s: %s", e.Method, e.Kind, e.Description)
}

// Reason is the error as stored in last_error columns: class and
// description, at most 200 bytes. The database refuses audit details of more
// than 2 KiB (arb.record_notifier_audit), so the reason must stay short.
func (e *Error) Reason() string { return truncate(e.Kind.String()+": "+e.Description, 200) }

// RightsMissing reports a 4xx answer that says the bot lacks rights in
// the chat.
func (e *Error) RightsMissing() bool {
	d := strings.ToLower(e.Description)
	return e.Kind == Rejected && (strings.Contains(d, "not enough rights") || strings.Contains(d, "administrator") ||
		strings.Contains(d, "chat_admin_required"))
}

// AsError returns the classified error, or an Unknown one for an error
// that did not come from a Client.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Kind: Unknown, Description: "unclassified error"}
}

// classify maps a library error and what the transport saw to a Kind.
// Every class the library distinguishes is mapped explicitly; only an
// unclassifiable error after the request was written is Unknown.
func classify(method string, err error, seen callView, r redactor) *Error {
	e := &Error{Method: method, Status: seen.status}
	var tooMany *bot.TooManyRequestsError
	var migrate *bot.MigrateError
	var transport *transportError
	switch {
	case errors.As(err, &tooMany):
		e.Kind = RetryAfter
		e.RetryAfter = time.Duration(max(tooMany.RetryAfter, 1)) * time.Second
		e.Description = describe(tooMany.Message, bot.ErrorTooManyRequests)
	case errors.Is(err, bot.ErrorUnauthorized):
		e.Kind, e.Description = Halt, describe(err.Error(), bot.ErrorUnauthorized)
	case errors.Is(err, bot.ErrorNotFound):
		e.Kind, e.Description = Halt, describe(err.Error(), bot.ErrorNotFound)
	case errors.Is(err, bot.ErrorForbidden):
		e.Kind, e.Description = Forbidden, describe(err.Error(), bot.ErrorForbidden)
	case errors.Is(err, bot.ErrorBadRequest):
		e.Kind, e.Description = Rejected, describe(err.Error(), bot.ErrorBadRequest)
	case errors.Is(err, bot.ErrorConflict):
		e.Kind, e.Description = Rejected, describe(err.Error(), bot.ErrorConflict)
	case errors.As(err, &migrate):
		e.Kind, e.Description = Rejected, "the chat was migrated"
	case errors.As(err, &transport):
		// A failed exchange: harmless to repeat only if nothing was written.
		e.Kind, e.Description = Unknown, "transport error after the request was written"
		if !seen.wrote {
			e.Kind, e.Description = Retry, "transport error before the request was written"
		}
	case seen.status == 401 || seen.status == 404:
		e.Kind, e.Description = Halt, fmt.Sprintf("HTTP %d", seen.status)
	case seen.status == 403:
		e.Kind, e.Description = Forbidden, "HTTP 403"
	case seen.status/100 == 4:
		e.Kind, e.Description = Rejected, fmt.Sprintf("HTTP %d", seen.status)
	case seen.status == 0 && !seen.wrote:
		// The library failed before sending (building the request).
		e.Kind, e.Description = Retry, "request not sent"
	default:
		// 5xx, an unparsable body or a body read error: the call may have
		// taken effect.
		e.Kind, e.Description = Unknown, fmt.Sprintf("unclassified response (HTTP %d)", seen.status)
	}
	e.Description = truncate(sanitize(r.redact(e.Description)), 150)
	return e
}

// describe extracts Telegram's description from the library's
// "<sentinel>, <description>" message.
func describe(msg string, sentinel error) string {
	d, found := strings.CutPrefix(msg, sentinel.Error()+", ")
	if !found {
		return ""
	}
	return d
}

var sensitiveText = regexp.MustCompile(`(?i)arbt_[A-Za-z0-9_-]+|https?://[^[:space:]]+`)

func sanitize(s string) string {
	s = sensitiveText.ReplaceAllString(s, "[redacted]")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
