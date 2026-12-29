package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// tmux tries a bare target as a pattern and then a prefix. With "work" gone,
// killing it must fail, not take "work-prod" with it; the same guess sent a
// remote attach into the wrong session.
func TestTargetsNameExactlyOneSession(t *testing.T) {
	privateServer(t)
	for _, name := range []string{"work-prod", "box/api-v2"} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("new-session %s: %v: %s", name, err, out)
		}
	}

	if err := KillOn("", "work"); err == nil {
		t.Error(`KillOn("", "work") succeeded with no such session`)
	}
	if _, err := RenameOn("", "work", "stolen"); err == nil {
		t.Error(`RenameOn("", "work") succeeded with no such session`)
	}
	if !hasSession("work-prod") {
		t.Fatal(`"work-prod" was killed or renamed by a command aimed at "work"`)
	}
	if hasSession("box/api") {
		t.Error(`hasSession("box/api") matched "box/api-v2"`)
	}

	if _, err := RenameOn("", "work-prod", "work"); err != nil || !hasSession("work") {
		t.Errorf("an exact rename must still work: %v", err)
	}
	if err := KillOn("", "work"); err != nil || hasSession("work") {
		t.Errorf("an exact kill must still work: %v", err)
	}
}

// A session whose name holds "|" used to split its own record and vanish, and
// with no locale -- what a non-interactive ssh has -- tmux prints "café" as
// "caf_" unless told otherwise. Read from a real server, because both claims
// are about what tmux prints.
func TestOddSessionNamesAreListed(t *testing.T) {
	privateServer(t)
	for _, v := range []string{"LANG", "LC_ALL", "LC_CTYPE"} {
		t.Setenv(v, "")
	}
	want := []string{"a|b", "café", "trailing|"}
	for _, name := range want {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("new-session %q: %v: %s", name, err, out)
		}
	}
	reading, err := readTmux(nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions, _ := Build(reading.sessOut, reading.paneOut, peerFleet{}, "")
	got := map[string]Session{}
	for _, s := range sessions {
		got[s.Name] = s
	}
	// Windows is the field before the name: a record split in the wrong place
	// would lose one or the other. Nothing about the pane is asserted, since
	// its process may not have started yet.
	for _, name := range want {
		if s, ok := got[name]; !ok || s.Windows != 1 {
			t.Errorf("%q: listed=%v, record %+v", name, ok, s)
		}
	}
}

// The same path exists on every machine that syncs a home directory, so a
// session joins only a peer running on this one.
func TestPeerJoinsBySameMachine(t *testing.T) {
	rows := []peerRow{
		{Name: "elsewhere", Up: true, Machine: "xps", Cwd: "/home/u/app"},
		{Name: "here", Up: true, Machine: "Omarchy", Cwd: "/home/u/app"},
		{Name: "old-cp3", Up: true, Cwd: "/home/u/legacy"}, // a cp3 that reports no machine
	}
	for _, tc := range []struct {
		machine, cwd, want string
	}{
		{"omarchy", "/home/u/app", "here"},
		{"xps", "/home/u/app", "elsewhere"},
		{"homelab", "/home/u/app", ""},
		{"homelab", "/home/u/legacy", "old-cp3"},
		{"", "/home/u/app", "elsewhere"}, // machine unknown: path alone, first row wins
	} {
		byCWD, byName := indexPeers(peerFleet{Rows: rows, Machine: tc.machine})
		if got := byCWD[tc.cwd]; got != tc.want {
			t.Errorf("machine %q, cwd %s: joined %q, want %q", tc.machine, tc.cwd, got, tc.want)
		}
		if len(byName) != len(rows) {
			t.Errorf("machine %q: names are fleet-wide, got %d of %d", tc.machine, len(byName), len(rows))
		}
	}
}

// cp3 renamed its marker file; a workspace may hold either, and the current
// name wins.
func TestPeerMarkerName(t *testing.T) {
	write := func(dir, file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	none, old, current, both := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(old, ".claude-peers-agent", "legacy\n")
	write(current, ".cp3-peer-name", "  keeper \nsecond line\n")
	write(both, ".claude-peers-agent", "legacy\n")
	write(both, ".cp3-peer-name", "keeper\n")

	for dir, want := range map[string]string{none: "", old: "legacy", current: "keeper", both: "keeper", "": ""} {
		if got := peerMarkerName(dir); got != want {
			t.Errorf("peerMarkerName(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestPiIsAnAgent(t *testing.T) {
	if !IsAgentApp("pi") || IsAgentApp("pip") {
		t.Error("pi must count as an agent, and only pi")
	}
}

// tmux installed with nothing running is an empty list, not a failure.
func TestNoServerIsAnEmptyList(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	dir, err := os.MkdirTemp("/tmp", "sessui")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")

	for name, list := range map[string]func() ([]Session, error){"List": List, "ListFast": ListFast} {
		if sessions, err := list(); err != nil || len(sessions) != 0 {
			t.Errorf("%s with no server: %d sessions, err %v", name, len(sessions), err)
		}
	}
}

// ssh exits 255 whatever went wrong; the error must carry what it printed.
func TestHostErrSaysWhy(t *testing.T) {
	_, err := exec.Command("sh", "-c",
		`echo "Warning: noise" >&2; echo "ssh: connect to host 10.0.0.9 port 22: No route to host" >&2; exit 255`).Output()
	if got := hostErr(context.Background(), err).Error(); got != "connect to host 10.0.0.9 port 22: No route to host" {
		t.Errorf("hostErr = %q", got)
	}

	// Nothing printed: the exit status is all there is.
	_, err = exec.Command("sh", "-c", "exit 255").Output()
	if got := hostErr(context.Background(), err).Error(); got != "exit status 255" {
		t.Errorf("silent failure: hostErr = %q", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := hostErr(ctx, errors.New("signal: killed")).Error(); !strings.Contains(got, "no answer in") {
		t.Errorf("timed out: hostErr = %q", got)
	}
}

func TestAbbreviatePath(t *testing.T) {
	for _, tc := range []struct{ path, home, want string }{
		{"/home/u/projects/work/app", "/home/u", "~/p/w/app"},
		{"/home/u", "/home/u", "~"},
		{"/home/user2/x", "/home/u", "/h/u/x"}, // a home that is only a prefix of the name is not home
		{"/var/log/nginx", "/home/u", "/v/l/nginx"},
		{"/home/u/été/notes", "/home/u", "~/é/notes"}, // first rune, not first byte
		{"/", "/home/u", "/"},
		{"", "/home/u", ""},
		{"/srv/app", "", "/s/app"},
	} {
		if got := AbbreviatePath(tc.path, tc.home); got != tc.want {
			t.Errorf("AbbreviatePath(%q, %q) = %q, want %q", tc.path, tc.home, got, tc.want)
		}
	}
}

func TestHumanizeDuration(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "now"},
		{-time.Minute, "now"}, // a clock that disagrees is not "-60s ago"
		{8 * time.Second, "8s"},
		{59 * time.Second, "59s"},
		{time.Minute, "1m"},
		{2 * time.Hour, "2h"},
		{24 * time.Hour, "1d"},
		{6 * 24 * time.Hour, "6d"},
		{7 * 24 * time.Hour, "1w"},
		{30 * 24 * time.Hour, "4w"},
	} {
		if got := humanizeDuration(tc.d); got != tc.want {
			t.Errorf("humanizeDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// fakeSSH puts a stand-in ssh first on PATH: it records that it ran and then
// stays up, as an attached ssh would. A rename it is asked to run over there
// just succeeds. Call it before privateServer, because a tmux server runs its
// panes with the PATH it was started with.
func fakeSSH(t *testing.T) (ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "ssh-ran")
	script := "#!/bin/sh\ncase \"$*\" in *rename-session*) printf '%s\\n' \"$*\" | sed -n \"s/.*rename-session -t \\\"\\$id\\\" -- '\\([^']*\\)'.*/\\1/p\"; exit 0 ;; esac\ntouch " + ran + "\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return ran
}

// hasSession reports whether the private server has a session with exactly
// this name.
func hasSession(name string) bool {
	_, ok := lookupSessionID(name)
	return ok
}

// sessionCount is how many sessions the private server has.
func sessionCount(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("tmux", "list-sessions", "-F", "x").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(out), "x")
}

// Opening a far session makes a view and takes the local tmux out of the way
// in it. A session that only looks like a view by its name keeps its prefix,
// and so does everything else.
func TestLocalTmuxStepsAsideInAView(t *testing.T) {
	sshRan := fakeSSH(t)
	privateServer(t)
	option := func(target, name string) string {
		t.Helper()
		// -A: an option the session does not set reads as the one it inherits.
		out, err := exec.Command("tmux", "show-options", "-A", "-v", "-t", target, name).Output()
		if err != nil {
			t.Fatalf("show-options %s %s: %v", target, name, err)
		}
		return strings.TrimSuffix(strings.TrimSpace(string(out)), "*")
	}
	settings := func(target string) string {
		return option(target, "prefix") + " " + option(target, "key-table") + " " + option(target, "status")
	}
	ordinary := settings("=probe:")

	lookalike := "box/api"
	if err := exec.Command("tmux", "new-session", "-d", "-s", lookalike, "cat").Run(); err != nil {
		t.Fatal(err)
	}
	// No client is attached in a test, so each switch itself fails; what it
	// does to the session on the way is what is under test.
	AttachRemote("mac", "new")
	Switch(lookalike)
	Switch("probe")

	// tmux returns before the pane's command has started.
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(sshRan); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Error("the new view did not run ssh")
			break
		}
	}
	v, err := findView("mac", "new")
	if err != nil || v.session == "" || !v.front {
		t.Fatalf("no view of mac's new was found by its tags: %+v %v", v, err)
	}
	for name, value := range map[string]string{
		"prefix": "None", "prefix2": "None", "key-table": proxyTable,
		"status": "off", "detach-on-destroy": "off",
	} {
		if got := option(v.session, name); got != value {
			t.Errorf("view: %s = %q, want %q", name, got, value)
		}
	}
	for _, name := range []string{lookalike, "probe"} {
		if got := settings(exact(name) + ":"); got != ordinary {
			t.Errorf("%s is not a view and changed: %q, was %q", name, got, ordinary)
		}
	}
	// A second enter goes back to the same view.
	before := sessionCount(t)
	AttachRemote("mac", "new")
	if got := sessionCount(t); got != before {
		t.Errorf("opening it again made another session: %d, was %d", got, before)
	}
}

// From a view that is already inside another tmux, a remote row does not
// open and no ssh runs: not to attach, and not to create a session first.
func TestNestedViewOpensNoRemote(t *testing.T) {
	sshRan := fakeSSH(t)
	privateServer(t)
	t.Setenv("SESSUI_NESTED", "1")
	err := AttachRemote("mac", "work")
	if !errors.Is(err, errNested) {
		t.Errorf("AttachRemote from a nested view: %v", err)
	}
	// The refusal names the keys that lead out: this tmux's own prefix.
	if err == nil || !strings.Contains(err.Error(), "C-b then d") {
		t.Errorf("the refusal does not say how to get back: %v", err)
	}
	if err := NewRemote("mac", "work"); !errors.Is(err, errNested) {
		t.Errorf("NewRemote from a nested view: %v", err)
	}
	if _, err := os.Stat(sshRan); err == nil {
		t.Error("ssh ran from a nested view")
	}
	if v, _ := findView("mac", "work"); v.session != "" {
		t.Error("a view was left behind")
	}
	// A view that is already open over here leads back out just the same.
	t.Setenv("SESSUI_NESTED", "")
	AttachRemote("home", "base")
	t.Setenv("SESSUI_NESTED", "1")
	if err := AttachRemote("home", "base"); !errors.Is(err, errNested) {
		t.Errorf("an open view entered from a nested one: %v", err)
	}
}

// The log is JSON lines in the state dir: a start record with the tmux and
// nesting facts, then each action with its outcome and, on failure, what the
// command printed. It is moved aside once it passes the limit.
func TestLogRecordsActionsAndRotates(t *testing.T) {
	privateServer(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("SESSUI_NESTED", "1")
	t.Cleanup(func() { Log = slog.New(slog.NewJSONHandler(io.Discard, nil)) })

	path := filepath.Join(state, "sessui", "sessui.log")
	if LogPath() != path {
		t.Fatalf("LogPath is %q", LogPath())
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, bytes.Repeat([]byte("x"), logLimit+1), 0o644)
	if err := OpenLog("v9.9.9"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + ".1"); err != nil || fi.Size() <= logLimit {
		t.Fatalf("the full log was not moved aside: %v", err)
	}

	KillOn("", "no-such-session")
	AttachRemote("box", "api")

	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("the log is %v, want 0600: it holds session and host names", fi.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("not a JSON line: %q", l)
		}
		lines = append(lines, rec)
	}
	if len(lines) != 3 {
		t.Fatalf("want start, kill, attach-remote; got %v", lines)
	}
	if s := lines[0]; s["msg"] != "start" || s["version"] != "v9.9.9" || s["nested"] != true || s["tmux"] == "" || s["utf8"] == nil {
		t.Errorf("start record: %v", s)
	}
	if k := lines[1]; k["msg"] != "kill-session" || k["level"] != "WARN" || !strings.Contains(k["err"].(string), "no-such-session") {
		t.Errorf("a failed kill should keep tmux's own words: %v", k)
	}
	if a := lines[2]; a["msg"] != "attach-remote" || !strings.Contains(a["err"].(string), "another tmux") {
		t.Errorf("a refused remote attach should say why: %v", a)
	}
}

// A view is what its tags say, never what a session is called. tmux-resurrect
// brings a view back after a restart as a plain shell under the same name:
// the far session must stay in the list, and opening it must make a real view
// beside that shell, not land in it, start an ssh into it, or kill it.
func TestAViewIsItsTagsNotItsName(t *testing.T) {
	sshRan := fakeSSH(t)
	privateServer(t)
	husk := viewLabel("mac", "work")
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", husk, "cat").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if v, _ := findView("mac", "work"); v.session != "" {
		t.Fatalf("a shell named %s was taken for the view: %+v", husk, v)
	}

	AttachRemote("mac", "work") // no client in a test: the switch fails, the view is made
	v, err := findView("mac", "work")
	if err != nil || v.session == "" {
		t.Fatalf("no view was opened beside the shell: %+v %v", v, err)
	}
	if !hasSession(husk) || !hasSession(husk+"-2") {
		t.Errorf("want the shell kept as %s and the view beside it as %s-2", husk, husk)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(sshRan); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the view did not run ssh")
		}
	}

	// What the list reads from tmux agrees: the view names its far session,
	// the shell with a view's name names nothing.
	listed, err := ListFast()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range listed {
		got[s.Name] = s.ViewHost + " " + s.ViewSession
	}
	if p := here.Load(); p == nil || *p != (view{}) {
		t.Errorf("with no client attached the read still says it is inside a view: %+v", p)
	}
	if got[husk] != " " || got[husk+"-2"] != "mac work" {
		t.Errorf("tags as listed: shell %q (want none), view %q (want \"mac work\")", got[husk], got[husk+"-2"])
	}

	// A local window opened in front of the view: it is still the view to go
	// back to, and no second one is made.
	exec.Command("tmux", "new-window", "-t", v.session, "cat").Run()
	before := sessionCount(t)
	AttachRemote("mac", "work")
	if again, _ := findView("mac", "work"); again.session != v.session || again.front || sessionCount(t) != before {
		t.Errorf("with a local window in front: view %+v (was %+v), %d sessions (was %d)", again, v, sessionCount(t), before)
	}

	// Renamed over there, the view follows the session, and its tag says so.
	if _, err := RenameOn("mac", "work", "job"); err != nil {
		t.Fatalf("RenameOn: %v", err)
	}
	if moved, _ := findView("mac", "job"); moved.session != v.session {
		t.Errorf("after the far rename the view is not found as job: %+v", moved)
	}
}

// The list shows a far session once, as itself, whether or not it is open
// here: the row is what its own machine says.
func TestAFarSessionIsOneRowOpenOrNot(t *testing.T) {
	var w Watcher
	w.store(RemoteHost{Alias: "mac", Seen: time.Now(), Sessions: []Session{
		{Name: "work", Host: "mac", Apps: []string{"nvim"}, CWD: "/far"},
		{Name: "omarchy/keeper", Host: "mac", ViewHost: "omarchy", ViewSession: "keeper"},
	}})
	merge := func(local ...Session) []Session { return Merge(local, &w, []string{"mac"}) }
	here.Store(nil)
	rows := merge(Session{Name: "mac/work"}) // a shell with a view's name
	if len(rows) != 2 || rows[0].Host != "" || rows[1].Name != "work" {
		t.Errorf("a shell named like a view hid the far session: %+v", rows)
	}

	rows = merge(Session{Name: "whatever", ViewHost: "mac", ViewSession: "work", CWD: "/here"}, Session{Name: "local"})
	if len(rows) != 2 {
		t.Fatalf("an open far session is one row beside the local one, got %+v", rows)
	}
	if r := rows[0]; r.Name != "work" || r.Host != "mac" || r.CWD != "/far" || len(r.Apps) != 1 {
		t.Errorf("the open far session should read as itself: %+v", r)
	}

	// Its machine stopped answering: the view is still the way in.
	var quiet Watcher
	rows = Merge([]Session{{Name: "x", ViewHost: "mac", ViewSession: "work"}}, &quiet, []string{"mac"})
	if len(rows) != 1 || rows[0].Host != "mac" || rows[0].Name != "work" {
		t.Errorf("an open view of a host that is not answering: %+v", rows)
	}

	// Opened from inside the view, the far session it shows is not offered.
	here.Store(&view{"mac", "work"})
	t.Cleanup(func() { here.Store(nil) })
	if rows = merge(Session{Name: "other"}); len(rows) != 1 {
		t.Errorf("the far session being viewed was offered from inside its view: %+v", rows)
	}
	here.Store(nil)

	// That machine's own view of somewhere else is never a row.
	for _, r := range merge() {
		if r.ViewHost != "" {
			t.Errorf("another machine's view was offered: %+v", r)
		}
	}
}

// The far side attaches as UTF-8 whatever locale ssh did or did not carry;
// without it every non-ASCII character in the view is drawn as "_". The
// command is separate arguments, so no shell on this machine parses it.
func TestViewCommand(t *testing.T) {
	argv := viewCommand("mac", "work", "")
	if len(argv) < 6 || argv[0] != "sh" || argv[1] != "-c" || argv[4] != "ssh" {
		t.Fatalf("view command: %q", argv)
	}
	if !strings.Contains(argv[2], `"$@"; tmux if-shell`) || !strings.Contains(argv[2], "switch-client -l") {
		t.Errorf("the view does not send its client back itself: %s", argv[2])
	}
	far := argv[len(argv)-1]
	if !strings.Contains(far, `[ "$s" = 'work' ]`) || !strings.Contains(far, `tmux -u attach -t "$id"`) {
		t.Errorf("far command does not resolve by exact name and attach to $id: %s", far)
	}
	if strings.Contains(far, "'$7'") || strings.Contains(far, "'=work'") {
		t.Errorf("far command must not hardcode cached id or =name: %s", far)
	}
	if !slices.Contains(argv, "ControlMaster=auto") || !slices.Contains(argv, "mac") {
		t.Errorf("ssh's arguments are not passed one by one: %q", argv)
	}
}

// Sessions whose names contain "." or ":" must be targeted by their "$N" id,
// never by "=name", because tmux still parses "." and ":" in a target and
// hits the wrong session or fails with "can't find pane".
func TestTargetsWithDotsAndColons(t *testing.T) {
	privateServer(t)
	for _, name := range []string{"app", "app.0", "api", "api:dev"} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("new-session %s: %v: %s", name, err, out)
		}
	}
	// tmux 3.4/3.5 store "." and ":" as "_"; then the names below are the
	// rewritten ones, and the same targeting must still hit exactly them.
	rewrites := !hasSession("app.0") || !hasSession("api:dev")
	app0, apiDev, v12 := storedAs("app.0", rewrites), storedAs("api:dev", rewrites), storedAs("v1.2", rewrites)
	if !hasSession(app0) || !hasSession(apiDev) {
		t.Fatalf("sessions stored as neither the typed nor the rewritten names (%q, %q)", app0, apiDev)
	}

	if err := KillOn("", app0); err != nil {
		t.Fatalf("KillOn(local, %s): %v", app0, err)
	}
	if !hasSession("app") || hasSession(app0) {
		t.Fatalf("after KillOn(local, %s): app=%v %s=%v", app0, hasSession("app"), app0, hasSession(app0))
	}
	if err := KillOn("", app0); err == nil || !hasSession("app") {
		t.Fatalf("second KillOn(local, %s): err=%v, app=%v", app0, err, hasSession("app"))
	}

	if _, err := RenameOn("", apiDev, "api-dev"); err != nil {
		t.Fatalf("RenameOn(local, %s): %v", apiDev, err)
	}
	if !hasSession("api") || !hasSession("api-dev") || hasSession(apiDev) {
		t.Fatalf("after RenameOn(local, %s): api=%v api-dev=%v %s=%v", apiDev, hasSession("api"), hasSession("api-dev"), apiDev, hasSession(apiDev))
	}

	// Attach a real client via a second isolated tmux server so New("v1.2")
	// exercises switch-client on a dotted session name.
	outerDir, err := os.MkdirTemp("/tmp", "sessui-outer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outerDir) })
	innerTmp := os.Getenv("TMUX_TMPDIR")
	outer := exec.Command("tmux", "new-session", "-d", "-s", "c", "env", "-u", "TMUX", "-u", "TMUX_PANE", "TMUX_TMPDIR="+innerTmp, "tmux", "attach-session", "-t", "probe")
	outer.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
	if out, err := outer.CombinedOutput(); err != nil {
		t.Fatalf("outer attach: %v: %s", err, out)
	}
	t.Cleanup(func() {
		kill := exec.Command("tmux", "kill-server")
		kill.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
		kill.Run()
	})
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _ := exec.Command("tmux", "list-clients", "-F", "#{client_session}").Output()
		if strings.TrimSpace(string(out)) == "probe" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("attached client never appeared: %q", string(out))
		}
	}

	if err := New("v1.2"); err != nil {
		t.Fatalf("New(v1.2): %v", err)
	}
	out, err := exec.Command("tmux", "list-clients", "-F", "#{client_session}").Output()
	if err != nil {
		t.Fatalf("list-clients: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != v12 {
		t.Errorf("client session after New(v1.2) = %q, want %q", got, v12)
	}
}

// sessui runs in a popup, inside tmux. A view's tags must land on the view,
// not on the pane sessui was opened from; tags lost that way made every visit
// open another view (box/api, box/api-2, ...) that nothing knew was one.
func TestAViewOpenedFromInsideTmuxIsTagged(t *testing.T) {
	fakeSSH(t)
	privateServer(t)
	out, err := exec.Command("tmux", "display-message", "-p", "-t", "=probe:", "#{socket_path},#{pid},0|#{pane_id}").Output()
	if err != nil {
		t.Fatal(err)
	}
	env, pane, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	t.Setenv("TMUX", env)
	t.Setenv("TMUX_PANE", pane)

	AttachRemote("mac", "work")
	v, err := findView("mac", "work")
	if err != nil || v.session == "" {
		t.Fatalf("the view was not found by its tags: %+v %v", v, err)
	}
	if got, _ := exec.Command("tmux", "show-options", "-p", "-v", "-t", pane, tagHost).Output(); len(got) > 0 {
		t.Errorf("the calling pane was tagged as a view of %q", strings.TrimSpace(string(got)))
	}
	before := sessionCount(t)
	AttachRemote("mac", "work")
	if got := sessionCount(t); got != before {
		t.Errorf("a second visit made another session: %d, was %d", got, before)
	}
}

// Taking a machine off the list closes its views here; nothing else goes.
func TestUnwatchingAHostClosesItsViews(t *testing.T) {
	fakeSSH(t)
	privateServer(t)
	AttachRemote("mac", "a")
	AttachRemote("mac", "b")
	AttachRemote("box", "c")
	if err := CloseViews("mac"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if v, _ := findView("mac", name); v.session != "" {
			t.Errorf("mac's %s is still open as %s", name, v.session)
		}
	}
	if v, _ := findView("box", "c"); v.session == "" {
		t.Error("box's view was closed too")
	}
	if exec.Command("tmux", "has-session", "-t", "=probe").Run() != nil {
		t.Error("a local session was closed")
	}
}

// Remote actions must bound how long ssh can hang against a sleeping host.
func TestRemoteActionsTimeOut(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SESSUI_NESTED", "")

	prev := hostTimeout
	hostTimeout = 100 * time.Millisecond
	t.Cleanup(func() { hostTimeout = prev })
	prevCreate := createTimeout
	createTimeout = 100 * time.Millisecond
	t.Cleanup(func() { createTimeout = prevCreate })

	for name, fn := range map[string]func() error{
		"NewRemote": func() error { return NewRemote("box", "work") },
		"runOn":     func() error { return runOn("box", "kill-session", "-t", "$1") },
	} {
		start := time.Now()
		err := fn()
		if err == nil || !strings.Contains(err.Error(), "no answer in") {
			t.Errorf("%s: err = %v, want timeout error", name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %v, expected timeout near %v", name, d, hostTimeout)
		}
	}
}

// farSSH starts an isolated far tmux server and puts a stand-in ssh first on
// PATH that runs its last argument with sh -c against that server. Call before
// privateServer so the local server inherits PATH.
func farSSH(t *testing.T) func(args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	farDir, err := os.MkdirTemp("/tmp", "sessui-far")
	if err != nil {
		t.Fatal(err)
	}
	farTmux := func(args ...string) (string, error) {
		cmd := exec.Command("tmux", append([]string{"-u"}, args...)...)
		cmd.Env = append(os.Environ(), "TMUX_TMPDIR="+farDir, "TMUX=", "TMUX_PANE=")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() {
		farTmux("kill-server")
		os.RemoveAll(farDir)
	})
	binDir := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\nexec env -u TMUX -u TMUX_PANE TMUX_TMPDIR=" + quote(farDir) + " sh -c \"$last\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SESSUI_NESTED", "")
	return farTmux
}

// Rename and RenameOn must pass "--" before the new name so names starting
// with "-" are not parsed as flags by tmux rename-session.
func TestRenameLeadingDash(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	for _, want := range []string{"-lead", "-t", "--"} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", "src", "cat").CombinedOutput(); err != nil {
			t.Fatalf("local new-session: %v: %s", err, out)
		}
		if _, err := RenameOn("", "src", want); err != nil {
			t.Errorf("RenameOn(local, src, %q): %v", want, err)
			KillOn("", "src")
			continue
		}
		if !hasSession(want) {
			t.Errorf("after RenameOn(local, src, %q), session %q not found", want, want)
		}
		KillOn("", want)
	}

	for _, want := range []string{"-lead", "-t", "--"} {
		out, err := farTmux("new-session", "-d", "-P", "-F", "#{session_id}", "-s", "src", "cat")
		if err != nil {
			t.Fatalf("far new-session: %v: %s", err, out)
		}
		id := strings.TrimSpace(out)
		if _, err := RenameOn("box", "src", want); err != nil {
			t.Errorf("RenameOn(box, src, %q): %v", want, err)
			farTmux("kill-session", "-t", id)
			continue
		}
		listed, _ := farTmux("list-sessions", "-F", "#{session_name}")
		if !slices.Contains(strings.Split(strings.TrimSuffix(listed, "\n"), "\n"), want) {
			t.Errorf("after RenameOn(box, src, %q), far sessions = %q", want, listed)
		}
		farTmux("kill-session", "-t", id)
	}
}

// NewRemote's far-side lookup must compare session names byte for byte so an
// existing name ending in "|" is found rather than re-created as a duplicate.
func TestNewRemoteTrailingPipe(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	if out, err := farTmux("new-session", "-d", "-s", "trailing|", "cat"); err != nil {
		t.Fatalf("far new-session: %v: %s", err, out)
	}
	newErr := NewRemote("box", "trailing|")
	if newErr != nil && strings.Contains(newErr.Error(), "duplicate session") {
		t.Fatalf("NewRemote missed existing trailing| session: %v", newErr)
	}
	if v, err := findView("box", "trailing|"); err != nil || v.session == "" {
		t.Fatalf("expected view for existing trailing| session, got %+v (findErr=%v, newErr=%v)", v, err, newErr)
	}
}

// A far row listed before its server restarted carries an id ("$0") that the
// restarted server gave to a different session. Kill, rename and the view
// resolve the row's name again at action time, so they fail on the missing
// name instead of hitting that session; names holding "." and ":" resolve by
// exact match rather than through tmux's target parser.
func TestStaleIDAndMissingIDResolveByExactName(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	if out, err := farTmux("new-session", "-d", "-s", "old", "cat"); err != nil {
		t.Fatalf("far new-session old: %v: %s", err, out)
	}
	listed := fetchHost(context.Background(), "box")
	if listed.Err != nil || len(listed.Sessions) != 1 || listed.Sessions[0].Name != "old" {
		t.Fatalf("far listing before restart: %+v", listed)
	}
	row := listed.Sessions[0]
	farTmux("kill-server")
	out, err := farTmux("new-session", "-d", "-P", "-F", "#{session_id}", "-s", "other", "cat")
	if err != nil {
		t.Fatalf("far new-session other: %v: %s", err, out)
	}
	if reused := strings.TrimSpace(out); reused != row.ID {
		t.Fatalf("expected restarted server to reuse the row's %s, got %s", row.ID, reused)
	}

	farHas := func(name string) bool {
		listed, err := farTmux("list-sessions", "-F", "#{session_name}")
		if err != nil {
			return false
		}
		return slices.Contains(strings.Split(strings.TrimSuffix(listed, "\n"), "\n"), name)
	}

	if err := KillOn(row.Host, row.Name); err == nil {
		t.Errorf("KillOn on the stale row (id %s) succeeded", row.ID)
	}
	if !farHas("other") {
		t.Fatalf("KillOn on the stale row killed %q, which reused %s", "other", row.ID)
	}
	if _, err := RenameOn(row.Host, row.Name, "stolen"); err == nil {
		t.Errorf("RenameOn on the stale row (id %s) succeeded", row.ID)
	}
	if !farHas("other") || farHas("stolen") {
		t.Fatalf("RenameOn on the stale row renamed %q, which reused %s", "other", row.ID)
	}
	argv := viewCommand(row.Host, row.Name, "")
	if out, err := runSSH(row.Host, argv[len(argv)-1], hostTimeout); err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Errorf("view of the stale row: out=%q err=%v, want can't find session", out, err)
	}

	t.Run("dots and colons", func(t *testing.T) {
		for _, name := range []string{"app", "app.0", "api:dev"} {
			if out, err := farTmux("new-session", "-d", "-s", name, "cat"); err != nil {
				t.Fatalf("far new-session %s: %v: %s", name, err, out)
			}
		}
		rewrites := !farHas("app.0") || !farHas("api:dev")
		app0, apiDev := storedAs("app.0", rewrites), storedAs("api:dev", rewrites)
		if !farHas(app0) || !farHas(apiDev) {
			t.Fatalf("far sessions stored as neither the typed nor the rewritten names (%q, %q)", app0, apiDev)
		}
		if err := KillOn("box", app0); err != nil {
			t.Errorf("KillOn(box, %s): %v", app0, err)
		}
		if !farHas("app") || farHas(app0) {
			t.Errorf("after KillOn(box, %s): app=%v %s=%v", app0, farHas("app"), app0, farHas(app0))
		}
		if _, err := RenameOn("box", apiDev, "api-dev"); err != nil {
			t.Errorf("RenameOn(box, %s): %v", apiDev, err)
		}
		if !farHas("api-dev") || farHas(apiDev) {
			t.Errorf("after RenameOn(box, %s): api-dev=%v %s=%v", apiDev, farHas("api-dev"), apiDev, farHas(apiDev))
		}
	})
}

// readTmux must trim only the trailing newline from the current session name
// and view tags so trailing spaces in session names like "dup " are preserved.
func TestReadTmuxPreservesTrailingSpace(t *testing.T) {
	privateServer(t)
	t.Cleanup(func() { here.Store(nil) })

	for _, name := range []string{"dup", "dup "} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("new-session %q: %v: %s", name, err, out)
		}
	}
	dupSpaceID, ok := lookupSessionID("dup ")
	if !ok {
		t.Fatal(`session "dup " missing`)
	}
	if out, err := exec.Command("tmux", "set-option", "-p", "-t", dupSpaceID+":", tagHost, "mac").CombinedOutput(); err != nil {
		t.Fatalf("set tagHost: %v: %s", err, out)
	}
	if out, err := exec.Command("tmux", "set-option", "-p", "-t", dupSpaceID+":", tagSession, "dup ").CombinedOutput(); err != nil {
		t.Fatalf("set tagSession: %v: %s", err, out)
	}

	outerDir, err := os.MkdirTemp("/tmp", "sessui-outer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outerDir) })
	innerTmp := os.Getenv("TMUX_TMPDIR")
	outer := exec.Command("tmux", "new-session", "-d", "-s", "c", "env", "-u", "TMUX", "-u", "TMUX_PANE", "TMUX_TMPDIR="+innerTmp, "tmux", "attach-session", "-t", dupSpaceID)
	outer.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
	if out, err := outer.CombinedOutput(); err != nil {
		t.Fatalf("outer attach: %v: %s", err, out)
	}
	t.Cleanup(func() {
		kill := exec.Command("tmux", "kill-server")
		kill.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
		kill.Run()
	})
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _ := exec.Command("tmux", "list-clients", "-F", "#{client_session}").Output()
		if strings.TrimSuffix(string(out), "\n") == "dup " {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("attached client never appeared: %q", string(out))
		}
	}

	reading, err := readTmux(nil)
	if err != nil {
		t.Fatalf("readTmux: %v", err)
	}
	if reading.current != "dup " {
		t.Errorf("reading.current = %q, want %q", reading.current, "dup ")
	}
	if p := here.Load(); p == nil || *p != (view{host: "mac", session: "dup "}) {
		t.Errorf("here = %+v, want {host:mac session:\"dup \"}", p)
	}
}

// tmux parses a lone ";" or a trailing ";" as a command separator unless
// escaped as "\;". Creating, renaming, and viewing sessions named ";" or
// ending in ";" must work both locally and remotely.
func TestSemicolonSessionName(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	// Local New and Rename with ";" and "end;".
	_ = New(";") // Switch fails with no client; the session must still exist
	if !hasSession(";") {
		t.Fatalf(`local New(";") did not create session ";"`)
	}
	if _, err := RenameOn("", ";", "end;"); err != nil {
		t.Fatalf(`local RenameOn("", ";", "end;"): %v`, err)
	}
	if !hasSession("end;") || hasSession(";") {
		t.Fatalf(`after local RenameOn("", ";", "end;"): end;=%v ;=%v`, hasSession("end;"), hasSession(";"))
	}
	if _, err := RenameOn("", "end;", ";"); err != nil {
		t.Fatalf(`local RenameOn("", "end;", ";"): %v`, err)
	}
	if !hasSession(";") {
		t.Fatalf(`after local RenameOn("", "end;", ";"): ;=%v`, hasSession(";"))
	}
	if err := KillOn("", ";"); err != nil {
		t.Fatalf(`local KillOn("", ";"): %v`, err)
	}

	farHas := func(name string) bool {
		listed, err := farTmux("list-sessions", "-F", "#{session_name}")
		if err != nil {
			return false
		}
		return slices.Contains(strings.Split(strings.TrimSuffix(listed, "\n"), "\n"), name)
	}

	// Remote NewRemote(";") creates ";" on the far server and opens a tagged view.
	if err := NewRemote("box", ";"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`NewRemote("box", ";"): %v`, err)
	}
	if !farHas(";") {
		t.Fatalf(`NewRemote("box", ";") did not create ";" on the far server`)
	}
	if v, err := findView("box", ";"); err != nil || v.session == "" {
		t.Fatalf(`view for remote ";" not found: %+v %v`, v, err)
	}

	// Remote RenameOn to "end;" and back to ";" updates both far session and view tag.
	if _, err := RenameOn("box", ";", "end;"); err != nil {
		t.Fatalf(`RenameOn("box", ";", "end;"): %v`, err)
	}
	if !farHas("end;") || farHas(";") {
		t.Fatalf(`after RenameOn to "end;": end;=%v ;=%v`, farHas("end;"), farHas(";"))
	}
	if v, _ := findView("box", "end;"); v.session == "" {
		t.Fatalf(`view tag was not updated to "end;"`)
	}
	if _, err := RenameOn("box", "end;", ";"); err != nil {
		t.Fatalf(`RenameOn("box", "end;", ";"): %v`, err)
	}
	if !farHas(";") {
		t.Fatalf(`after RenameOn back to ";": ;=%v`, farHas(";"))
	}
	if v, _ := findView("box", ";"); v.session == "" {
		t.Fatalf(`view tag was not updated back to ";"`)
	}
}

// tmux stores "\" in a view's label as "\\", so a tag aimed at the label
// missed: the view was left untagged and hidden, and every enter made another.
// Tagged by the pane id creation printed, a second enter reuses the one view.
func TestViewOfABackslashNameIsTaggedOnce(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	if out, err := farTmux("new-session", "-d", "-s", `a\b`, "cat"); err != nil {
		t.Fatalf("far new-session: %v: %s", err, out)
	}
	stored := `a\\b` // the name the far list offers as the row
	for i := range 2 {
		if err := AttachRemote("box", stored); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("enter %d: %v", i+1, err)
		}
	}
	if v, err := findView("box", stored); err != nil || v.session == "" {
		t.Errorf("no tagged view of box's %s: %+v %v", stored, v, err)
	}
	if got := sessionCount(t); got != 2 {
		out, _ := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output()
		t.Errorf("want probe and one view, got %d sessions: %q", got, out)
	}
}

// attachClient attaches a real client to target on the private server, from a
// second isolated server, so switch-client has a client to move.
func attachClient(t *testing.T, target string) {
	t.Helper()
	outerDir, err := os.MkdirTemp("/tmp", "sessui-outer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outerDir) })
	outer := exec.Command("tmux", "new-session", "-d", "-s", "c", "env", "-u", "TMUX", "-u", "TMUX_PANE", "TMUX_TMPDIR="+os.Getenv("TMUX_TMPDIR"), "tmux", "attach-session", "-t", target)
	outer.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
	if out, err := outer.CombinedOutput(); err != nil {
		t.Fatalf("outer attach: %v: %s", err, out)
	}
	t.Cleanup(func() {
		kill := exec.Command("tmux", "kill-server")
		kill.Env = append(os.Environ(), "TMUX_TMPDIR="+outerDir, "TMUX=")
		kill.Run()
	})
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out, _ := exec.Command("tmux", "list-clients").Output(); len(out) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("attached client never appeared")
		}
	}
}

// tmux stores a "\" in a name as "\\", so the session New just made is not
// found again by the name typed. New switches to the id creation printed.
func TestNewSwitchesToTheSessionItMade(t *testing.T) {
	privateServer(t)
	attachClient(t, "probe")
	if err := New(`a\b`); err != nil {
		t.Fatalf(`New(a\b): %v`, err)
	}
	out, _ := exec.Command("tmux", "list-clients", "-F", "#{client_session}").Output()
	if got := strings.TrimSpace(string(out)); got != `a\\b` {
		t.Errorf(`client is on %q after New(a\b), want the stored a\\b`, got)
	}
}

// The same rewrite over there: NewRemote's view attaches to the id creation
// printed and is tagged with the name tmux stored, so the view stays open on
// the new session instead of closing on "can't find session".
func TestNewRemoteViewAttachesToTheSessionItMade(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	if err := NewRemote("box", `a\b`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`NewRemote(box, a\b): %v`, err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _ := farTmux("list-clients", "-F", "#{client_session}")
		if strings.TrimSpace(out) == `a\\b` {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf(`no view attached to the far a\\b: clients %q`, out)
		}
	}
	if v, err := findView("box", `a\\b`); err != nil || v.session == "" {
		t.Errorf(`the view is not tagged with the stored name a\\b: %+v %v`, v, err)
	}
}

// new-session -s and rename-session expand formats in a name: "#{session_id}"
// came out "$1" and "fix#S" "fix". Each name round-trips through create and
// rename, here and over there. "a\;" cannot: tmux stores every "\" as "\\",
// so the best it gets is "a\\;", which at least is not the different name "a;".
func TestNamesWithHashRoundTrip(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	names := func(list string) []string { return strings.Split(strings.TrimSuffix(list, "\n"), "\n") }
	localNames := func() []string {
		out, _ := exec.Command("tmux", "-u", "list-sessions", "-F", "#{session_name}").Output()
		return names(string(out))
	}
	farNames := func() []string {
		out, _ := farTmux("list-sessions", "-F", "#{session_name}")
		return names(out)
	}
	for _, tc := range []struct{ typed, stored string }{
		{"#{session_id}", "#{session_id}"},
		{"fix#S", "fix#S"},
		{"h#", "h#"},
		{"##", "##"},
		{"x#;", "x#;"},
		{`a\;`, `a\\;`},
	} {
		renamed := "r" + tc.typed
		renamedStored := "r" + tc.stored
		if err := New(tc.typed); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("New(%q): %v", tc.typed, err)
		}
		if got := localNames(); !slices.Contains(got, tc.stored) {
			t.Errorf("New(%q): local sessions %q, want %q", tc.typed, got, tc.stored)
			continue
		}
		if got, err := RenameOn("", tc.stored, renamed); err != nil || got != renamedStored || !slices.Contains(localNames(), renamedStored) {
			t.Errorf("RenameOn(local, %q, %q): got %q err %v, sessions %q", tc.stored, renamed, got, err, localNames())
		}

		if err := NewRemote("box", tc.typed); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("NewRemote(%q): %v", tc.typed, err)
		}
		if got := farNames(); !slices.Contains(got, tc.stored) {
			t.Errorf("NewRemote(%q): far sessions %q, want %q", tc.typed, got, tc.stored)
			continue
		}
		if got, err := RenameOn("box", tc.stored, renamed); err != nil || got != renamedStored || !slices.Contains(farNames(), renamedStored) {
			t.Errorf("RenameOn(box, %q, %q): got %q err %v, far sessions %q", tc.stored, renamed, got, err, farNames())
		}
	}
}

// A far tmux with no server running starts one and loads its tmux.conf on
// new-session, which can outlast hostTimeout. Creating gets its own longer
// bound; kill still gives up after hostTimeout.
func TestNewRemoteOutlastsHostTimeout(t *testing.T) {
	farTmux := farSSH(t)
	far, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	slow := t.TempDir()
	if err := os.WriteFile(filepath.Join(slow, "ssh"), []byte("#!/bin/sh\nsleep 0.5\nexec "+quote(far)+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", slow+string(os.PathListSeparator)+os.Getenv("PATH"))
	privateServer(t)

	prev := hostTimeout
	hostTimeout = 200 * time.Millisecond
	t.Cleanup(func() { hostTimeout = prev })

	if err := NewRemote("box", "work"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf("NewRemote on a slow far side: %v", err)
	}
	if out, err := farTmux("has-session", "-t", "=work"); err != nil {
		t.Fatalf("far work was not created: %v: %s", err, out)
	}
	if err := KillOn("box", "work"); err == nil || !strings.Contains(err.Error(), "no answer in") {
		t.Errorf("KillOn on a slow far side: %v, want a hostTimeout error", err)
	}
}

// Renaming a session to a name tmux rewrites (e.g. r\s -> r\\s) returns the
// stored name and retags any local view with it, so both the watcher cache and
// reopening the far row match the stored name instead of making a second view.
func TestRenameRewrittenNameRetagsView(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	if out, err := farTmux("new-session", "-d", "-s", "old", "cat"); err != nil {
		t.Fatalf("far new-session: %v: %s", err, out)
	}
	if err := AttachRemote("box", "old"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf("AttachRemote(box, old): %v", err)
	}
	before, err := findView("box", "old")
	if err != nil || before.session == "" {
		t.Fatalf("no view for old: %+v %v", before, err)
	}

	var w Watcher
	w.store(RemoteHost{Alias: "box", Seen: time.Now(), Sessions: []Session{{Name: "old", Host: "box"}}})

	stored, err := RenameOn("box", "old", `r\s`)
	if err != nil {
		t.Fatalf(`RenameOn(box, old, r\s): %v`, err)
	}
	if stored != `r\\s` {
		t.Fatalf(`RenameOn(box, old, r\s) stored = %q, want %q`, stored, `r\\s`)
	}
	w.RenameCached("box", "old", stored)
	if local, err := ListFast(); err != nil {
		t.Fatalf("ListFast: %v", err)
	} else {
		rows := Merge(local, &w, []string{"box"})
		var farRows []string
		for _, r := range rows {
			if r.Host == "box" {
				farRows = append(farRows, r.Name)
			}
		}
		if !slices.Equal(farRows, []string{`r\\s`}) {
			t.Errorf("merged far rows after rename = %q, want [%q]", farRows, `r\\s`)
		}
	}
	after, err := findView("box", `r\\s`)
	if err != nil || after.session != before.session {
		t.Fatalf(`view after rename to r\s: got %+v (err=%v), want session %s tagged r\\s`, after, err, before.session)
	}
	if err := AttachRemote("box", `r\\s`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`AttachRemote(box, r\\s): %v`, err)
	}
	if got := sessionCount(t); got != 2 {
		t.Errorf("reopening renamed far row made a second view: %d sessions, want 2", got)
	}

	if out, err := exec.Command("tmux", "new-session", "-d", "-s", "src", "cat").CombinedOutput(); err != nil {
		t.Fatalf("local new-session: %v: %s", err, out)
	}
	if got, err := RenameOn("", "src", `r\s`); err != nil || got != `r\\s` {
		t.Errorf(`RenameOn("", "src", r\s) = (%q, %v), want (%q, nil)`, got, err, `r\\s`)
	}
}

// Creating the same rewritten name twice locally must switch to the existing
// session instead of failing with "duplicate session: a\\b".
func TestNewDuplicateRewrittenNameSwitches(t *testing.T) {
	privateServer(t)
	attachClient(t, "probe")

	for _, tc := range []struct{ typed, stored string }{
		{`a\b`, `a\\b`},
		{`a\b `, `a\\b `},
	} {
		if err := New(tc.typed); err != nil {
			t.Fatalf("first New(%q): %v", tc.typed, err)
		}
		if err := Switch("probe"); err != nil {
			t.Fatalf("Switch(probe): %v", err)
		}
		before := sessionCount(t)
		if err := New(tc.typed); err != nil {
			t.Fatalf("second New(%q): %v", tc.typed, err)
		}
		out, _ := exec.Command("tmux", "-u", "list-clients", "-F", "#{client_session}").Output()
		if got := strings.TrimSuffix(string(out), "\n"); got != tc.stored {
			t.Errorf("client session after second New(%q) = %q, want %q", tc.typed, got, tc.stored)
		}
		if got := sessionCount(t); got != before {
			t.Errorf("second New(%q) changed session count to %d, want %d", tc.typed, got, before)
		}
	}
}

// Creating the same rewritten name twice on a remote host must attach to the
// existing far session (reusing an open view or opening one tagged with the
// stored name) instead of failing with "duplicate session: a\\b".
func TestNewRemoteDuplicateRewrittenNameAttaches(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	if err := NewRemote("box", `a\b`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`first NewRemote(box, a\b): %v`, err)
	}
	v1, err := findView("box", `a\\b`)
	if err != nil || v1.session == "" {
		t.Fatalf(`no view after first NewRemote(box, a\b): %+v %v`, v1, err)
	}

	// Second call while the view is already open reuses it.
	if err := NewRemote("box", `a\b`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`second NewRemote(box, a\b): %v`, err)
	}
	if got := sessionCount(t); got != 2 {
		t.Errorf("second NewRemote made another view: %d sessions, want 2", got)
	}

	// With the view closed, calling NewRemote again opens a view onto the
	// existing far a\\b session instead of failing with duplicate session.
	if err := CloseViews("box"); err != nil {
		t.Fatalf("CloseViews(box): %v", err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out, _ := farTmux("list-clients"); strings.TrimSpace(out) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first view's far client did not disconnect after CloseViews")
		}
	}
	if err := NewRemote("box", `a\b`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf(`third NewRemote(box, a\b) after CloseViews: %v`, err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _ := farTmux("list-clients", "-F", "#{client_session}")
		if strings.TrimSpace(out) == `a\\b` {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf(`no view attached to far a\\b after CloseViews: clients %q`, out)
		}
	}
	if v2, err := findView("box", `a\\b`); err != nil || v2.session == "" {
		t.Errorf(`no tagged view for a\\b after third NewRemote: %+v %v`, v2, err)
	}
}
