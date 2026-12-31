package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Aero123421/runherd/internal/config"
)

// printable drops control characters. Names of jobs and branches come from
// people outside, and a terminal obeys what is hidden in them.
type printable struct{ w io.Writer }

func (p printable) Write(b []byte) (int, error) {
	clean := make([]byte, 0, len(b))
	for rest := b; len(rest) > 0; {
		r, n := utf8.DecodeRune(rest)
		if r == '\n' || r == '\t' || !unicode.IsControl(r) && !unicode.Is(unicode.Bidi_Control, r) {
			clean = append(clean, rest[:n]...)
		}
		rest = rest[n:]
	}
	n, err := p.w.Write(clean)
	if err == nil && n != len(clean) {
		err = io.ErrShortWrite
	}
	return len(b), err
}

func (c *cli) setWriteErr(err error) {
	if c.writeErr == nil && err != nil {
		c.writeErr = err
	}
}

func (c *cli) warn(format string, args ...any) {
	if c.errOut != nil {
		_, _ = fmt.Fprintf(c.errOut, format+"\n", args...)
	}
}

// noteOut returns where human-only interactive prompts should go without
// corrupting stdout in --json mode.
func (c *cli) noteOut() io.Writer {
	if c.json {
		if c.errOut != nil {
			return c.errOut
		}
		return io.Discard
	}
	if c.out != nil {
		return c.out
	}
	return io.Discard
}

func (c *cli) note(format string, args ...any) {
	if c.writeErr != nil {
		return
	}
	if _, err := fmt.Fprintf(c.noteOut(), format+"\n", args...); err != nil && !c.json {
		c.setWriteErr(err)
	}
}

// print writes v as JSON if that is asked for, and calls human otherwise.
func (c *cli) print(v any, human func()) error {
	if !c.json {
		if human != nil {
			human()
		}
		return c.writeErr
	}
	if c.writeErr != nil {
		return c.writeErr
	}
	e := json.NewEncoder(c.out)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		c.setWriteErr(err)
		return err
	}
	return nil
}

func (c *cli) line(format string, args ...any) {
	if c.writeErr != nil {
		return
	}
	if _, err := fmt.Fprintf(c.out, format+"\n", args...); err != nil {
		c.setWriteErr(err)
	}
}

// table prints rows in columns.
func (c *cli) table(header string, rows [][]string) {
	if c.writeErr != nil {
		return
	}
	if len(rows) == 0 {
		c.line("None.")
		return
	}
	w := tabwriter.NewWriter(c.out, 0, 0, 3, ' ', 0)
	if _, err := fmt.Fprintln(w, strings.Join(strings.Fields(header), "\t")); err != nil {
		c.setWriteErr(err)
		return
	}
	for _, r := range rows {
		for i := range r {
			if r[i] == "" {
				r[i] = "-"
			}
			r[i] = strings.Map(func(r rune) rune {
				if r == '\t' || r == '\n' {
					return ' '
				}
				return r
			}, r[i])
		}
		if _, err := fmt.Fprintln(w, strings.Join(r, "\t")); err != nil {
			c.setWriteErr(err)
			return
		}
	}
	if err := w.Flush(); err != nil {
		c.setWriteErr(err)
	}
}

// span is a length of time in the two units that matter.
func span(d time.Duration) string {
	switch d = max(d, 0); {
	case d < 90*time.Second:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

// ago says how long something has been, and nothing for the zero time.
func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return span(time.Since(t)) + " ago"
}

func size(n int64) string { return config.Bytes(n).String() }

func labels(m map[string]string) string {
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, " ")
}

// count is a number with its noun.
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
