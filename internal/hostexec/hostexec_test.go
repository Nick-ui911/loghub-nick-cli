package hostexec

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

func TestFake(t *testing.T) {
	f := &Fake{Handlers: map[string]Handler{
		"ok":  Out("hi"),
		"bad": Fail(3, "boom"),
	}}
	ctx := context.Background()
	if out, err := f.Run(ctx, "ok", "a", "b"); err != nil || string(out) != "hi" {
		t.Fatalf("ok: %q %v", out, err)
	}
	var ee *ExitError
	if _, err := f.Run(ctx, "bad"); !errors.As(err, &ee) || ee.Code != 3 {
		t.Fatalf("bad: %v", err)
	}
	if _, err := f.Run(ctx, "missing"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := f.LookPath("missing"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("lookpath: %v", err)
	}
	if got := f.Calls(); len(got) != 3 || got[0] != "ok a b" {
		t.Fatalf("calls: %q", got)
	}
}

func TestOSExitError(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	_, err := OS{}.Run(context.Background(), "sh", "-c", "echo oops >&2; exit 4")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 4 || ee.Stderr != "oops\n" {
		t.Fatalf("got %#v", err)
	}
}
