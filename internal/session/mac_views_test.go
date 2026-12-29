package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Native Claude Code on macOS runs as ~/.local/share/claude/versions/<semver>,
// and Darwin's proc_bsdinfo reports that version filename in pane_current_command.
func TestMacClaudeVersionCommandIsClaude(t *testing.T) {
	for _, cmd := range []string{"2.1.358", "2.1.332-rc.1", "claude"} {
		if !IsAgentApp(cmd) {
			t.Errorf("IsAgentApp(%q) = false, want true", cmd)
		}
		if got := canonicalCommand(cmd); got != "claude" {
			t.Errorf("canonicalCommand(%q) = %q, want claude", cmd, got)
		}
	}
	for _, notClaude := range []string{"3.8", "123", "node", "v2.1.358"} {
		if canonicalCommand(notClaude) == "claude" {
			t.Errorf("canonicalCommand(%q) falsely folded to claude", notClaude)
		}
	}

	sessOut := "$1|1700000000|1700000100|0|1|1700000100|kbgen-perf\n"
	paneOut := "$1|1|1|0|%1|30|working|||nvim|/Users/u/projects/kbgen-perf|vim\n"
	// Make the 13-field paneFormat record with pane_current_command = "2.1.358".
	paneOut = strings.Join([]string{
		"$1", "1", "1", "0", "%1", "30", "working", "", "", "",
		"2.1.358", "/Users/u/projects/kbgen-perf", "✳ Site traffic tracking",
	}, "|") + "\n"

	sessions, agentPanes := Build(sessOut, paneOut, peerFleet{}, "")
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}
	s := sessions[0]
	if !s.Agent || !slices.Contains(s.Apps, "claude") {
		t.Errorf("Mac version-named Claude not recognized: Agent=%v Apps=%v", s.Agent, s.Apps)
	}
	if s.State != StateWorking {
		t.Errorf("State = %v, want StateWorking from OSC 7501 working", s.State)
	}
	if s.Summary != "Site traffic tracking" {
		t.Errorf("Summary = %q, want %q", s.Summary, "Site traffic tracking")
	}
	if ref, ok := agentPanes["kbgen-perf"]; !ok || ref.ID != "%1" {
		t.Errorf("agentPanes missing kbgen-perf: %+v", agentPanes)
	}
}

// On macOS, cp3 0.8.2+ records LocalHostName ("macbook1") while older or
// hostname-derived peers record "macbook1.local" or "Mac", and a workspace
// often runs both a primary Claude peer ("kbgen") and a pi peer ("kbgen-pi").
func TestMacLocalHostNameAndTwinPeerJoin(t *testing.T) {
	origHost := osHostname
	local := LocalMachine()
	osHostname = func() (string, error) { return "Mac", nil }
	t.Cleanup(func() { osHostname = origHost })

	for _, rec := range []string{local, local + ".local", "Mac", "Mac.local"} {
		if !sameMachine(rec, local) {
			t.Errorf("sameMachine(%q, %q) = false, want true", rec, local)
		}
	}
	if sameMachine("foreign-box", local) && !strings.EqualFold(local, "foreign-box") {
		t.Errorf("sameMachine matched foreign-box against %q", local)
	}

	sessOut := strings.Join([]string{
		"$1|1700000000|1700000100|0|1|1700000100|kbgen",
		"$2|1700000000|1700000090|0|1|1700000090|kbgen-pi",
		"$3|1700000000|1700000080|0|1|1700000080|webapp",
	}, "\n") + "\n"
	mkPane := func(sid, pid, cmd, cwd string) string {
		return strings.Join([]string{sid, "1", "1", "0", pid, "24", "", "", "", "", cmd, cwd, ""}, "|")
	}
	paneOut := strings.Join([]string{
		mkPane("$1", "%1", "2.1.358", "/Users/u/projects/kbgen"),
		mkPane("$2", "%2", "pi", "/Users/u/projects/kbgen"),
		mkPane("$3", "%3", "2.1.358", "/Users/u/projects/app"),
	}, "\n") + "\n"

	fleet := peerFleet{
		Reachable: true,
		Machine:   local,
		Rows: []peerRow{
			// Listed before kbgen so a naive first-match-by-cwd would bind kbgen -> kbgen-pi.
			{Name: "kbgen-pi", Up: true, Runtime: "pi", Machine: local + ".local", Cwd: "/Users/u/projects/kbgen"},
			{Name: "kbgen", Up: true, Runtime: "claude", Machine: local, Cwd: "/Users/u/projects/kbgen", Summary: "Shellsmith"},
			{Name: "app-pi", Up: true, Runtime: "pi", Machine: "Mac", Cwd: "/Users/u/projects/app"},
			{Name: "app-main", Up: true, Runtime: "claude", Machine: local, Cwd: "/Users/u/projects/app"},
		},
	}

	sessions, _ := Build(sessOut, paneOut, fleet, "")
	got := map[string]Session{}
	for _, s := range sessions {
		got[s.Name] = s
	}
	if got["kbgen"].PeerName != "kbgen" || !got["kbgen"].PeerUp {
		t.Errorf("kbgen bound to %q (up=%v), want kbgen", got["kbgen"].PeerName, got["kbgen"].PeerUp)
	}
	if got["kbgen-pi"].PeerName != "kbgen-pi" || !got["kbgen-pi"].PeerUp {
		t.Errorf("kbgen-pi bound to %q (up=%v), want kbgen-pi", got["kbgen-pi"].PeerName, got["kbgen-pi"].PeerUp)
	}
	if got["webapp"].PeerName != "app-main" || !got["webapp"].PeerUp {
		t.Errorf("webapp bound to %q (up=%v), want primary non-pi peer app-main", got["webapp"].PeerName, got["webapp"].PeerUp)
	}
}

func TestPiSummaryStripsMarkerAndRejectsEchoes(t *testing.T) {
	cases := []struct {
		title, sess, peer, cwd, want string
	}{
		{"π - Public repository request - data-marquee", "data-marquee-pi", "data-marquee-pi", "/p/data-marquee", "Public repository request"},
		{"π - coordinator", "coordinator-pi", "coordinator-pi", "/p/coordinator", ""},
		{"π - builder-area", "caretaker-pi", "caretaker-pi", "/p/builder-area", ""},
		{"✳ Plan email infrastructure", "mail", "mail-peer", "/p/mail", "Plan email infrastructure"},
	}
	for _, tc := range cases {
		if got := agentSummary(tc.title, tc.sess, tc.peer, tc.cwd); got != tc.want {
			t.Errorf("agentSummary(%q, %q, %q, %q) = %q, want %q", tc.title, tc.sess, tc.peer, tc.cwd, got, tc.want)
		}
	}
}

// attachPTY attaches a real background PTY client to sessionName on the
// current TMUX_TMPDIR server and returns its tmux client_name ("/dev/pts/N")
// and a function that writes raw keystrokes to the client's terminal master.
func attachPTY(t *testing.T, sessionName string) (clientName string, typeKeys func(string)) {
	t.Helper()
	py := "/usr/bin/python3"
	if _, err := os.Stat(py); err != nil {
		var lpErr error
		py, lpErr = exec.LookPath("python3")
		if lpErr != nil {
			t.Skip("no python3 for PTY client")
		}
	}
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	inFile := filepath.Join(dir, "keys")
	stop := filepath.Join(dir, "stop")

	code := `
import fcntl, os, pty, select, struct, subprocess, sys, termios
sess, ready, in_file, stop = sys.argv[1:5]
m, s = pty.openpty()
fcntl.ioctl(s, termios.TIOCSWINSZ, struct.pack("HHHH", 30, 110, 0, 0))
tty_name = os.ttyname(s)
env = dict(os.environ)
env.pop("TMUX", None)
env.pop("TMUX_PANE", None)
env["TERM"] = "xterm-256color"  # CI runners have no TERM; tmux attach refuses without one
p = subprocess.Popen(["tmux", "-f", "/dev/null", "attach", "-t", sess], stdin=s, stdout=s, stderr=s, env=env, close_fds=True)
os.close(s)
open(ready, "w").write(tty_name)
offset = 0
while p.poll() is None and not os.path.exists(stop):
    r, _, _ = select.select([m], [], [], 0.03)
    if r:
        try: os.read(m, 4096)
        except OSError: break
    if os.path.exists(in_file):
        data = open(in_file, "rb").read()
        if len(data) > offset:
            os.write(m, data[offset:])
            offset = len(data)
p.terminate()
try: os.close(m)
except OSError: pass
`
	cmd := exec.Command(py, "-I", "-c", code, sessionName, ready, inFile, stop)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pty client: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(stop, []byte("1"), 0o600)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(ready); err == nil && len(b) > 0 {
			tty := strings.TrimSpace(string(b))
			out, _ := exec.Command("tmux", "list-clients", "-F", "#{client_tty}|#{client_name}|#{client_session}").Output()
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				f := strings.SplitN(line, "|", 3)
				if len(f) == 3 && (f[0] == tty || f[1] == tty) && f[2] == sessionName {
					return f[1], func(s string) {
						fh, err := os.OpenFile(inFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
						if err == nil {
							_, _ = fh.WriteString(s)
							_ = fh.Close()
						}
						time.Sleep(80 * time.Millisecond)
					}
				}
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("PTY client never attached to %s", sessionName)
	return "", nil
}

func clientSessions(t *testing.T) map[string]string {
	t.Helper()
	out, err := exec.Command("tmux", "list-clients", "-F", "#{client_name}|#{client_session}").Output()
	if err != nil {
		t.Fatalf("list-clients: %v", err)
	}
	m := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if c, s, ok := strings.Cut(line, "|"); ok {
			m[c] = s
		}
	}
	return m
}

// Killing a remote session closes its local view pane, drops the view session,
// and returns an attached client to the session it came from (switch-client -l).
func TestKillRemoteSessionClosesLocalViewAndReturnsClient(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	if out, err := farTmux("new-session", "-d", "-s", "work", "cat"); err != nil {
		t.Fatalf("far new-session: %v: %s", err, out)
	}
	c1, _ := attachPTY(t, "probe")
	t.Setenv("SESSUI_CLIENT", c1)

	if err := AttachRemote("box", "work"); err != nil {
		t.Fatalf("AttachRemote: %v", err)
	}
	v, err := findView("box", "work")
	if err != nil || v.session == "" {
		t.Fatalf("view not found after AttachRemote: %+v (%v)", v, err)
	}
	if got := clientSessions(t)[c1]; got != "box/work" {
		t.Fatalf("client %s on %q, want box/work", c1, got)
	}

	if err := KillOn("box", "work"); err != nil {
		t.Fatalf("KillOn(box, work): %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		vNow, _ := findView("box", "work")
		if vNow.session == "" && !hasSession("box/work") && clientSessions(t)[c1] == "probe" {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("view cleanup incomplete: hasSession(box/work)=%v client=%q", hasSession("box/work"), clientSessions(t)[c1])
}

// Reproduces and verifies the fix for BACKLOG's cold-remote-create bug: when a
// second client attached to the server becomes active while a cold ssh create
// is running, SESSUI_CLIENT pins switch-client to the client that opened the
// popup instead of switching the other client and leaving the caller behind.
func TestColdRemoteCreatePinsSwitchingClient(t *testing.T) {
	farTmux := farSSH(t)
	slowSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	slowDir := t.TempDir()
	// Simulate a 400ms cold ssh handshake before forwarding to farSSH.
	script := "#!/bin/sh\nsleep 0.4\nexec " + quote(slowSSH) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(slowDir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", slowDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	privateServer(t)
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", "other", "cat").CombinedOutput(); err != nil {
		t.Fatalf("new-session other: %v: %s", err, out)
	}

	cOrigin, _ := attachPTY(t, "probe")
	cOther, pokeOther := attachPTY(t, "other")
	t.Setenv("SESSUI_CLIENT", cOrigin)

	done := make(chan error, 1)
	go func() {
		done <- NewRemote("box", "cold")
	}()
	// Mid-flight during the 400ms cold ssh, cOther becomes the server's most
	// recently active client.
	time.Sleep(120 * time.Millisecond)
	pokeOther("\x00")

	if err := <-done; err != nil {
		t.Fatalf("NewRemote(box, cold): %v", err)
	}
	if out, err := farTmux("has-session", "-t", "=cold"); err != nil {
		t.Fatalf("far session cold missing: %v (%s)", err, out)
	}
	cs := clientSessions(t)
	if cs[cOrigin] != "box/cold" {
		t.Errorf("caller client %s was left behind on %q, want box/cold", cOrigin, cs[cOrigin])
	}
	if cs[cOther] != "other" {
		t.Errorf("bystander client %s was hijacked onto %q, want other", cOther, cs[cOther])
	}
}

// Session-switch prefix chords inside a remote view move the local client
// rather than drifting the far view onto another far session.
func TestRemoteViewPrefixSwitchChordsStayLocal(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)

	for _, name := range []string{"far-a", "far-b"} {
		if out, err := farTmux("new-session", "-d", "-s", name, "cat"); err != nil {
			t.Fatalf("far new-session %s: %v: %s", name, err, out)
		}
	}

	// Load sessui.tmux key tables into the local private server.
	dir := t.TempDir()
	pluginBody, err := os.ReadFile("../../sessui.tmux")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessui.tmux"), pluginBody, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessui"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("bash", filepath.Join(dir, "sessui.tmux")).CombinedOutput(); err != nil {
		t.Fatalf("load sessui.tmux: %v: %s", err, out)
	}

	c1, typeOnC1 := attachPTY(t, "probe")
	t.Setenv("SESSUI_CLIENT", c1)
	if err := AttachRemote("box", "far-a"); err != nil {
		t.Fatalf("AttachRemote(far-a): %v", err)
	}
	// Wait until the far client is attached to far-a.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := farTmux("list-clients", "-F", "#{client_session}")
		if strings.TrimSpace(out) == "far-a" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}

	// Type real Ctrl-b then L on c1's terminal so tmux routes it through
	// sessui-remote -> sessui-remote-prefix.
	typeOnC1("\x02")
	typeOnC1("L")

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if clientSessions(t)[c1] == "probe" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if got := clientSessions(t)[c1]; got != "probe" {
		t.Fatalf("prefix L inside view left local client on %q, want probe", got)
	}
	farClient, _ := farTmux("list-clients", "-F", "#{client_session}")
	if got := strings.TrimSpace(farClient); got != "far-a" {
		t.Fatalf("far view client drifted to %q, want far-a", got)
	}
}
