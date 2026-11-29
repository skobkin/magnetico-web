//go:build loadtest

package cli

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestA11yBrowserHandoff prepares the real web binary with every kind of page the application serves
// (sign-in, registration, search, details with a file list, account, API documentation, and the
// administration pages with crawler telemetry charts), signs in a regular user and an administrator,
// and hands both sessions to the headless-browser driver (docs/wip/51-measurements/a11y-browser.js)
// through MAGNETICO_A11Y_HANDOFF, then waits for its result file. Issue #51 review: the driver runs
// axe-core, keyboard navigation, focus visibility, zoom and reflow checks. Explicit and manual: it
// needs a headless Chromium and Node (the driver's header has the commands), so it skips otherwise.
func TestA11yBrowserHandoff(t *testing.T) {
	handoff := os.Getenv("MAGNETICO_A11Y_HANDOFF")
	if handoff == "" {
		t.Skip("MAGNETICO_A11Y_HANDOFF is not set")
	}
	bin := buildBinary(t)
	dsn := initializedDatabase(t, bin)
	if out, code := runDevSeed(t, bin, dsn, "--confirm-development-database"); code != 0 {
		t.Fatalf("dev seed-torrents: %d\n%s", code, out)
	}
	const adminPW, userPW = "a11y-admin-password-1", "a11y-user-password-1"
	for _, args := range [][]string{
		{"user", "add", "root"}, {"user", "set-password", "root"}, {"user", "set-role", "root", "admin"},
		{"user", "add", "--invites", "3", "alice"}, {"user", "set-password", "alice"},
	} {
		stdin := ""
		if args[1] == "set-password" {
			stdin = map[string]string{"root": adminPW, "alice": userPW}[args[2]] + "\n"
		}
		if out, errOut, code := runWebAdminBinary(t, bin, dsn, stdin, nil, args...); code != 0 {
			t.Fatalf("%v: %d %s%s", args, code, out, errOut)
		}
	}
	// An open and a revoked invitation make the administration list worth reading (none is used: that needs a registration);
	// one open invitation is kept for the register page.
	sqlExec(t, dsn, `UPDATE magnetico_web.invites SET revoked_at = now() WHERE id = (SELECT min(id) FROM magnetico_web.invites)`)
	invite := sqlString(t, dsn, `SELECT code FROM magnetico_web.invites WHERE used_by IS NULL AND revoked_at IS NULL ORDER BY id DESC LIMIT 1`)
	// Quarantined records, so the table is rendered with rows.
	for i := 1; i <= 3; i++ {
		sqlExec(t, dsn, `INSERT INTO magnetico_ingest.quarantine (info_hash, format, payload, payload_bytes, reason_code, detail, attempts, received_at)
			VALUES (decode(repeat('0' || $1::text, 20), 'hex'), 1, '\x00', 1, 'invalid_payload', 'fixture record ' || $1::text, 3, now() - interval '1 hour')`, strconv.Itoa(i))
	}
	ids := seedTelemetryFixture(t, bin, dsn)
	bigID := sqlString(t, dsn, `SELECT id::text FROM magneticod.torrents ORDER BY file_count DESC, id LIMIT 1`)
	smallID := sqlString(t, dsn, `SELECT id::text FROM magneticod.torrents WHERE file_count = 1 ORDER BY id LIMIT 1`)
	w := startWeb(t, bin, dsn, "http")
	defer stopWeb(t, w)

	u, _ := url.Parse("http://" + w.addr)
	session := func(user, pw string) []map[string]string {
		br := newBrowser(t, w.addr)
		if resp := br.login(user, pw); resp.StatusCode != 303 {
			t.Fatalf("login %s: %d", user, resp.StatusCode)
		}
		var cookies []map[string]string
		for _, c := range br.c.Jar.Cookies(u) {
			cookies = append(cookies, map[string]string{"name": c.Name, "value": c.Value})
		}
		return cookies
	}
	time.Sleep(11 * time.Second) // the administration read model caches for 10 s: let it see the fixture
	b, _ := json.Marshal(map[string]any{
		"base":    "http://" + w.addr,
		"user":    session("alice", userPW),
		"admin":   session("root", adminPW),
		"ids":     ids,
		"invite":  invite,
		"bigID":   bigID,
		"smallID": smallID,
	})
	result := handoff + ".result"
	_ = os.Remove(result)
	if err := os.WriteFile(handoff, b, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(handoff)
	deadline := time.Now().Add(20 * time.Minute)
	for {
		raw, err := os.ReadFile(result)
		if err == nil && bytes.Contains(raw, []byte(`"done":true`)) {
			t.Logf("browser result: %s", strings.TrimSpace(string(raw)))
			if !bytes.Contains(raw, []byte(`"ok":true`)) {
				t.Errorf("the browser driver reported an error: %s", raw)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no browser result")
		}
		time.Sleep(500 * time.Millisecond)
	}
}
