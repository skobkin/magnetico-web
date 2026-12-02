package diagnostics

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/ui"
)

func logger() (*slog.Logger, *bytes.Buffer) {
	var b bytes.Buffer
	return slog.New(slog.NewTextHandler(&b, nil)), &b
}

// check reports a finding with its id when found, else nothing.
func check(id string, found bool) Check {
	return Check{ID: id, Run: func(context.Context) (Finding, bool, error) {
		return Finding{ID: id, Kind: ui.CalloutInfo}, found, nil
	}}
}

func ids(findings []Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, f.ID)
	}
	return out
}

func TestRunKeepsTheOrderOfTheChecks(t *testing.T) {
	t.Parallel()
	log, out := logger()
	got := ids(New(check("c", true), check("quiet", false), check("a", true), check("b", true)).Run(context.Background(), log))
	if want := []string{"c", "a", "b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("findings %v, want %v", got, want)
	}
	if out.Len() != 0 {
		t.Fatalf("logged without a failure: %s", out)
	}
}

type secretError struct{}

func (secretError) Error() string { return "postgres://user:hunter2@db/magnetico" }

// A failing check yields no finding, even if it also reports one; the log
// names the check and the type of the error, never its text.
func TestRunSkipsAndLogsAFailingCheck(t *testing.T) {
	t.Parallel()
	log, out := logger()
	failing := Check{ID: "broken", Run: func(context.Context) (Finding, bool, error) {
		return Finding{ID: "broken"}, true, secretError{}
	}}
	pointer := Check{ID: "also-broken", Run: func(context.Context) (Finding, bool, error) {
		return Finding{}, false, errors.New("secret text")
	}}
	got := ids(New(check("a", true), failing, pointer, check("b", true)).Run(context.Background(), log))
	if want := []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("findings %v, want %v", got, want)
	}
	logged := out.String()
	for _, s := range []string{"level=WARN", "check=broken", "error_type=diagnostics.secretError", "check=also-broken", "error_type=errors.errorString"} {
		if !strings.Contains(logged, s) {
			t.Errorf("the log lacks %q: %s", s, logged)
		}
	}
	for _, s := range []string{"hunter2", "postgres://", "secret text"} {
		if strings.Contains(logged, s) {
			t.Errorf("the log carries the error text %q: %s", s, logged)
		}
	}
}

func TestRunPassesItsContextToTheChecks(t *testing.T) {
	t.Parallel()
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "request")
	log, _ := logger()
	var got any
	New(Check{ID: "a", Run: func(ctx context.Context) (Finding, bool, error) {
		got = ctx.Value(key{})
		return Finding{}, false, nil
	}}).Run(ctx, log)
	if got != "request" {
		t.Fatalf("context value %v", got)
	}
}

func TestNoChecksAndNoSetFindNothing(t *testing.T) {
	t.Parallel()
	log, _ := logger()
	var none *Set
	for name, s := range map[string]*Set{"nil": none, "empty": New(), "quiet": New(check("a", false))} {
		if got := s.Run(context.Background(), log); len(got) != 0 {
			t.Errorf("%s: findings %v", name, got)
		}
	}
}

func TestSMTPUnconfigured(t *testing.T) {
	t.Parallel()
	log, _ := logger()
	if got := New(SMTPUnconfigured(true)).Run(context.Background(), log); len(got) != 0 {
		t.Fatalf("configured: %v", got)
	}
	got := New(SMTPUnconfigured(false)).Run(context.Background(), log)
	want := []Finding{{
		ID: "smtp-unconfigured", Kind: ui.CalloutWarning, Title: "SMTP is not configured",
		Body: []ui.Block{
			ui.Para(ui.Plain("Password reset by email is unavailable to users of this server because SMTP is not configured. " +
				"Configure SMTP to let users verify their addresses and reset their passwords by email.")),
			ui.Para(ui.Plain("Set "), ui.Span{Text: "MAGNETICO_WEB_SMTP_HOST", Code: true},
				ui.Plain(" and the other SMTP settings described in the web deployment guide.")),
		},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unconfigured: %+v, want %+v", got, want)
	}
	if SMTPUnconfigured(false).ID != got[0].ID {
		t.Fatal("the check and its finding have different ids")
	}
}
