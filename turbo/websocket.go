package turbo

import (
	"context"
	"html"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
)

// WebSocketOptions configures a reconnecting WebSocket Turbo Stream source
// rendered by WebSocketSource. Zero values take the client's defaults:
// terminal close code 1008, 1s to 30s exponential backoff, and 75s stale
// connection detection.
type WebSocketOptions struct {
	// TerminalCodes are WebSocket close codes that stop reconnection
	// (default: 1008). Set DisableTerminalCodes to reconnect on every code.
	TerminalCodes []int
	// DisableTerminalCodes reconnects even on close code 1008.
	DisableTerminalCodes bool
	// StaleAfter is how long an idle open socket may go without activity
	// before visibility or online recovery replaces it (default: 75s). A
	// negative value disables stale detection.
	StaleAfter time.Duration
	// PauseWhenHidden closes the socket after the tab stays hidden for this
	// duration and reopens it when the tab becomes visible again. Zero keeps
	// the socket open while hidden.
	PauseWhenHidden time.Duration
	// InitialDelay is the first reconnect backoff delay (default: 1s).
	InitialDelay time.Duration
	// MaxDelay caps the exponential backoff delay (default: 30s).
	MaxDelay time.Duration
}

// WebSocketSource renders a <gantry-turbo-stream-source> element that
// subscribes the page to Turbo Stream messages over a reconnecting WebSocket
// at src (a relative path such as "/ws/events" or a ws:// or wss:// URL).
// The page's import map must pin Gantry's built-in modules (assets.PinGantry)
// and import "@hotwired/turbo" before "@gantry/ws".
func WebSocketSource(src string, opts ...WebSocketOptions) templ.Component {
	var o WebSocketOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return templ.ComponentFunc(func(_ context.Context, w io.Writer) error {
		var b strings.Builder
		b.WriteString(`<gantry-turbo-stream-source src="` + html.EscapeString(src) + `"`)
		if o.DisableTerminalCodes {
			b.WriteString(` terminal-codes=""`)
		} else if len(o.TerminalCodes) > 0 {
			var parts []string
			for _, code := range o.TerminalCodes {
				if code > 0 {
					parts = append(parts, strconv.Itoa(code))
				}
			}
			if len(parts) > 0 {
				b.WriteString(` terminal-codes="` + strings.Join(parts, ",") + `"`)
			}
		}
		if o.StaleAfter < 0 {
			b.WriteString(` stale-after-ms="0"`)
		} else if o.StaleAfter > 0 {
			b.WriteString(` stale-after-ms="` + durationMillis(o.StaleAfter) + `"`)
		}
		if o.PauseWhenHidden > 0 {
			b.WriteString(` pause-when-hidden-ms="` + durationMillis(o.PauseWhenHidden) + `"`)
		}
		if o.InitialDelay > 0 {
			b.WriteString(` initial-delay-ms="` + durationMillis(o.InitialDelay) + `"`)
		}
		if o.MaxDelay > 0 {
			b.WriteString(` max-delay-ms="` + durationMillis(o.MaxDelay) + `"`)
		}
		b.WriteString(`></gantry-turbo-stream-source>`)
		_, err := io.WriteString(w, b.String())
		return err
	})
}

func durationMillis(d time.Duration) string {
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return strconv.FormatInt(ms, 10)
}
