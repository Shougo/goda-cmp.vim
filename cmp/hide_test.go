package cmp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/Shougo/goda.vim/sdk"
)

type namedUI string

func (u namedUI) Name() string                                    { return string(u) }
func (namedUI) Show(context.Context, sdk.Host, ShowRequest) error { return nil }
func (namedUI) Hide(context.Context, sdk.Host) error              { return nil }

// A UI hidden with a context a newer request canceled is not logged: that
// request hides or shows the UI itself. Other errors are.
func TestLogHide(t *testing.T) {
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(out); log.SetFlags(flags) })

	logHide(namedUI("native"), nil)
	logHide(namedUI("native"), context.Canceled)
	logHide(namedUI("native"), fmt.Errorf("nvim: %w", context.Canceled))
	logHide(namedUI("pum"), errors.New("E117: Unknown function"))

	got := strings.TrimSpace(buf.String())
	if want := "cmp: ui pum: hide: E117: Unknown function"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}
