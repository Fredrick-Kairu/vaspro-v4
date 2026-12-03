package environment_test

import (
	"errors"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]environment.Environment{
		"live":    environment.Live,
		"sandbox": environment.Sandbox,
	} {
		got, err := environment.Parse(in)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "Live", "SANDBOX", " live", "test", "production"} {
		if _, err := environment.Parse(in); !errors.Is(err, environment.ErrUnknown) {
			t.Errorf("%q: %v, want ErrUnknown", in, err)
		}
	}
}

func TestCheck(t *testing.T) {
	if err := environment.Check(environment.Live, environment.Live); err != nil {
		t.Errorf("live for live: %v", err)
	}
	if err := environment.Check(environment.Sandbox, environment.Sandbox); err != nil {
		t.Errorf("sandbox for sandbox: %v", err)
	}
	for _, c := range []struct{ serves, got environment.Environment }{
		{environment.Live, environment.Sandbox},
		{environment.Sandbox, environment.Live},
		{environment.Live, ""},
		{environment.Sandbox, "other"},
	} {
		if err := environment.Check(c.serves, c.got); !errors.Is(err, environment.ErrWrong) {
			t.Errorf("an adapter for %q given %q: %v, want ErrWrong", c.serves, c.got, err)
		}
	}
}
