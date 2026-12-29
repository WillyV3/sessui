package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// oddNames are the names the review attacks with: tmux formats, separators,
// escapes, whitespace, flags, target syntax and non-ASCII.
var oddNames = []string{
	"#", "##", "#{session_id}", "#{", "a#S", "x#", "#[fg=red]",
	";", "a;b", "end;", `a\;`, `\`, `a\b`,
	"dup ", " lead", "-x", "--",
	"a:b", "a.b", "$1", "=x",
	"héllo", "日本",
}

// tmuxRewritesDotsAndColons reports whether this tmux turns "." and ":" into
// "_" in session names (observed on tmux 3.4 and 3.5a; 3.8+ keeps them).
func tmuxRewritesDotsAndColons(t *testing.T) bool {
	t.Helper()
	out, err := exec.Command("tmux", "new-session", "-d", "-P", "-F", "#{session_id}|#{session_name}", "-s", "probe.dot", "cat").CombinedOutput()
	if err != nil {
		t.Fatalf("probe dot session: %v: %s", err, out)
	}
	id, stored, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	exec.Command("tmux", "kill-session", "-t", id).Run()
	return stored != "probe.dot"
}

// storedAs is the name tmux keeps for a typed one: "\" is vis-encoded as "\\",
// and older tmux also rewrites "." and ":" to "_".
func storedAs(name string, rewritesDotColon bool) string {
	s := strings.ReplaceAll(name, `\`, `\\`)
	if rewritesDotColon {
		s = strings.NewReplacer(":", "_", ".", "_").Replace(s)
	}
	return s
}

func clientSession(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("tmux", "-u", "list-clients", "-F", "#{client_session}").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func TestBreakNewOddNamesLocal(t *testing.T) {
	privateServer(t)
	rewrites := tmuxRewritesDotsAndColons(t)
	attachClient(t, "probe")
	for _, name := range oddNames {
		if err := New(name); err != nil {
			t.Errorf("New(%q): %v", name, err)
			continue
		}
		want := storedAs(name, rewrites)
		if got := clientSession(t); got != want {
			t.Errorf("New(%q): client on %q, want %q", name, got, want)
		}
		// A second New of the same name is the duplicate path: it must land on
		// the same session and make no other.
		before := sessionCount(t)
		if err := New(name); err != nil {
			t.Errorf("second New(%q): %v", name, err)
		}
		if got := clientSession(t); got != want {
			t.Errorf("second New(%q): client on %q, want %q", name, got, want)
		}
		if after := sessionCount(t); after != before {
			t.Errorf("second New(%q) made a session: %d -> %d", name, before, after)
		}
	}
}

func farNames(t *testing.T, farTmux func(...string) (string, error)) []string {
	t.Helper()
	out, err := farTmux("list-sessions", "-F", "#{session_name}")
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// viewCount is how many panes here are tagged as a view of host's name.
func viewCount(t *testing.T, host, name string) int {
	t.Helper()
	out, err := tmuxRead("list-panes", "-a", "-F", viewFormat).Output()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.SplitSeq(string(out), "\n") {
		if f := strings.SplitN(line, "|", 5); len(f) == 5 && f[3] == host && f[4] == name {
			n++
		}
	}
	return n
}

func waitFarClient(t *testing.T, farTmux func(...string) (string, error), want string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _ := farTmux("list-clients", "-F", "#{client_session}")
		if slices.Contains(strings.Split(strings.TrimSuffix(out, "\n"), "\n"), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("no view attached to far %q: clients %q", want, out)
			return
		}
	}
}

func TestBreakNewRemoteOddNames(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	rewrites := tmuxRewritesDotsAndColons(t)
	for _, name := range oddNames {
		if err := NewRemote("box", name); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("NewRemote(%q): %v", name, err)
			continue
		}
		want := storedAs(name, rewrites)
		if !slices.Contains(farNames(t, farTmux), want) {
			t.Errorf("NewRemote(%q): far has %q, want %q", name, farNames(t, farTmux), want)
			continue
		}
		if n := viewCount(t, "box", want); n != 1 {
			t.Errorf("NewRemote(%q): %d views tagged %q", name, n, want)
		}
		waitFarClient(t, farTmux, want)
		// Entering the listed row again reuses the view.
		if err := AttachRemote("box", want); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("AttachRemote(%q): %v", want, err)
		}
		if n := viewCount(t, "box", want); n != 1 {
			t.Errorf("after re-enter of %q: %d views", want, n)
		}
		// NewRemote of the same typed name again: duplicate or lookup path.
		if err := NewRemote("box", name); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("second NewRemote(%q): %v", name, err)
		}
		if n := viewCount(t, "box", want); n != 1 {
			t.Errorf("after second NewRemote(%q): %d views", name, n)
		}
	}
}

// A view opened by name ("" id) resolves the name over there through the
// local tmux new-session argv; the far lookup holds "#{...}" which local tmux
// must not expand.
func TestBreakAttachRemoteByNameAttaches(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	for _, name := range []string{"w", "a#b", "#{session_id}", "end;"} {
		if out, err := farTmux("new-session", "-d", "-s", tmuxName(name), "cat"); err != nil {
			t.Fatalf("far new-session %q: %v: %s", name, err, out)
		}
		if err := AttachRemote("box", name); err != nil && !strings.Contains(err.Error(), "no current client") {
			t.Errorf("AttachRemote(%q): %v", name, err)
		}
		waitFarClient(t, farTmux, name)
	}
}

// bannerSSH wraps the stand-in ssh farSSH put on PATH so a login banner and
// warnings come before (and optionally after) what the far command prints.
func bannerSSH(t *testing.T, after string) {
	t.Helper()
	inner, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'Welcome to box | motd'\necho 'Warning: Permanently added box' >&2\n" + quote(inner) + " \"$@\"\nrc=$?\n" + after + "\nexit $rc\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestBreakNewRemoteBannerBefore(t *testing.T) {
	farTmux := farSSH(t)
	bannerSSH(t, "")
	privateServer(t)
	if err := NewRemote("box", "work"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf("NewRemote with banner: %v", err)
	}
	if n := viewCount(t, "box", "work"); n != 1 {
		t.Errorf("%d views of work", n)
	}
	// Duplicate path behind a banner: far a\\b exists, typed a\b.
	if out, err := farTmux("new-session", "-d", "-s", `a\b`, "cat"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := NewRemote("box", `a\b`); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatalf("NewRemote dup with banner: %v", err)
	}
	if n := viewCount(t, "box", `a\\b`); n != 1 {
		t.Errorf("%d views of a\\\\b", n)
	}
	waitFarClient(t, farTmux, `a\\b`)
}

// A line printed after the far command (a logout script, a mux warning) makes
// NewRemote report failure for a session it made.
func TestBreakNewRemoteLineAfter(t *testing.T) {
	farTmux := farSSH(t)
	bannerSSH(t, "echo 'Shared connection to box closed.' >&2")
	privateServer(t)
	err := NewRemote("box", "work")
	made := slices.Contains(farNames(t, farTmux), "work")
	if err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Errorf("NewRemote with a trailing line: %v (far session made: %v)", err, made)
	}
}

// failTag puts a tmux first on PATH that refuses set-option -p, so openView's
// tag fails after the view exists. Call before privateServer.
func failTag(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("no tmux")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = set-option ] && [ \"$2\" = -p ] && [ -n \"$FAIL_TAG\" ]; then echo 'refused' >&2; exit 1; fi\nexec " + quote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A tag failure kills only the view just made: never the caller's session,
// never a session whose name looks like the view's id or label.
func TestBreakTagFailureKillsOnlyTheView(t *testing.T) {
	fakeSSH(t)
	failTag(t)
	privateServer(t)
	for _, name := range []string{"$1", "$2", "$3", "box/w", "box/w-2"} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("new-session %q: %v: %s", name, err, out)
		}
	}
	before := farNamesLocal(t)
	t.Setenv("FAIL_TAG", "1")
	if err := AttachRemote("box", "w"); err == nil {
		t.Fatal("AttachRemote succeeded with tagging refused")
	}
	if after := farNamesLocal(t); !slices.Equal(before, after) {
		t.Errorf("sessions before %q, after %q", before, after)
	}
}

func farNamesLocal(t *testing.T) []string {
	t.Helper()
	out, err := tmuxRead("list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		t.Fatal(err)
	}
	names := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	slices.Sort(names)
	return names
}

// ssh that fails at once: the view's pane dies before or after the tag.
// Whatever wins, nothing is left behind and the error says something.
func TestBreakViewOfAnUnreachableHost(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho 'ssh: connect to host box port 22: Connection refused' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SESSUI_NESTED", "")
	privateServer(t)
	for i := range 20 {
		err := AttachRemote("box", "w")
		start := time.Now()
		deadline := start.Add(3 * time.Second)
		got := sessionCount(t)
		for got != 1 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			got = sessionCount(t)
		}
		if got != 1 {
			t.Logf("try %d: %v", i, err)
			out, _ := exec.Command("tmux", "list-sessions").Output()
			t.Fatalf("try %d: left %d sessions: %s", i, got, out)
		}
		t.Logf("try %d: %v (count=1 in %v)", i, err, time.Since(start).Round(time.Millisecond))
	}
}

// A timeout after the far side made the session: the next NewRemote finds it.
func TestBreakTimeoutMidCreate(t *testing.T) {
	farTmux := farSSH(t)
	bannerSSH(t, "sleep 2")
	privateServer(t)
	prev := createTimeout
	createTimeout = 500 * time.Millisecond
	t.Cleanup(func() { createTimeout = prev })
	err := NewRemote("box", "slow")
	if err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("want timeout, got %v", err)
	}
	for deadline := time.Now().Add(3 * time.Second); !slices.Contains(farNames(t, farTmux), "slow"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("far never made slow: %q", farNames(t, farTmux))
		}
	}
	createTimeout = 5 * time.Second
	if err := NewRemote("box", "slow"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Errorf("retry: %v", err)
	}
	if got := farNames(t, farTmux); len(got) != 1 {
		t.Errorf("far sessions after retry: %q", got)
	}
}

// ssh whose grandchild keeps stderr open (an old OpenSSH ControlPersist
// master): the command worked, but runSSH reports it failed.
func TestBreakRunSSHInheritedPipe(t *testing.T) {
	farTmux := farSSH(t)
	bannerSSH(t, "(sleep 3 &)")
	privateServer(t)
	err := NewRemote("box", "piped")
	made := slices.Contains(farNames(t, farTmux), "piped")
	if err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Errorf("NewRemote with a lingering grandchild: %v (far session made: %v)", err, made)
	}
}

func TestBreakRenameOntoExisting(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	for _, n := range []string{"a", "b"} {
		exec.Command("tmux", "new-session", "-d", "-s", n, "cat").Run()
		farTmux("new-session", "-d", "-s", n, "cat")
	}
	if _, err := RenameOn("", "a", "b"); err == nil || !hasSession("a") {
		t.Errorf("local rename onto existing: err=%v a=%v", err, hasSession("a"))
	}
	if err := AttachRemote("box", "a"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatal(err)
	}
	if _, err := RenameOn("box", "a", "b"); err == nil {
		t.Errorf("remote rename onto existing succeeded")
	}
	if viewCount(t, "box", "a") != 1 || viewCount(t, "box", "b") != 0 {
		t.Errorf("view retagged on a failed rename: a=%d b=%d", viewCount(t, "box", "a"), viewCount(t, "box", "b"))
	}
	// Rename onto a name that only collides after tmux stores it.
	farTmux("new-session", "-d", "-s", `c\d`, "cat")
	if _, err := RenameOn("box", "a", `c\d`); err == nil {
		t.Errorf(`remote rename a -> c\d succeeded with c\\d existing`)
	}
}

// RenameOn returns the stored name and the cache, view tag and far list agree.
func TestBreakRenameStoredRoundTrip(t *testing.T) {
	farTmux := farSSH(t)
	privateServer(t)
	farTmux("new-session", "-d", "-s", "src", "cat")
	var w Watcher
	w.Refresh(t.Context(), []string{"box"})
	if err := AttachRemote("box", "src"); err != nil && !strings.Contains(err.Error(), "no current client") {
		t.Fatal(err)
	}
	cur := "src"
	for _, to := range []string{`a\b`, "#{session_id}", "x#", "end;", "héllo", "dup "} {
		stored, err := RenameOn("box", cur, to)
		if err != nil {
			t.Errorf("RenameOn(%q -> %q): %v", cur, to, err)
			break
		}
		if want := storedAs(to, false); stored != want {
			t.Errorf("RenameOn(%q) stored %q, want %q", to, stored, want)
		}
		w.RenameCached("box", cur, stored)
		cached := w.Snapshot([]string{"box"})[0].Sessions
		if len(cached) != 1 || cached[0].Name != stored {
			t.Errorf("cache after rename to %q: %+v", to, cached)
		}
		if !slices.Contains(farNames(t, farTmux), stored) {
			t.Errorf("far list %q lacks %q", farNames(t, farTmux), stored)
		}
		if viewCount(t, "box", stored) != 1 {
			t.Errorf("view not retagged to %q", stored)
		}
		fresh := fetchHost(t.Context(), "box")
		if len(fresh.Sessions) != 1 || fresh.Sessions[0].Name != stored {
			t.Errorf("fresh far list after rename to %q: %+v", to, fresh.Sessions)
		}
		cur = stored
	}
}

func TestBreakConcurrentNewLocal(t *testing.T) {
	privateServer(t)
	attachClient(t, "probe")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() { errs[i] = New("same") })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("New %d: %v", i, err)
		}
	}
	if got := clientSession(t); got != "same" {
		t.Errorf("client on %q", got)
	}
}

// tmux copies a run of "#" followed by "[" verbatim (a style), so doubling it
// is not an escape: "#[fg=red]" typed raw is stored as typed, escaped it is
// stored "##[fg=red]".
func TestBreakHashBracketIsNotEscaped(t *testing.T) {
	privateServer(t)
	for _, name := range []string{"#[fg=red]", "a#[b", "x##[y"} {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "cat").CombinedOutput(); err != nil {
			t.Fatalf("raw new-session %q: %v: %s", name, err, out)
		}
		rawOK := hasSession(name)
		exec.Command("tmux", "kill-session", "-t", "="+name).Run()
		out, err := exec.Command("tmux", "new-session", "-d", "-P", "-F", "#{session_name}", "-s", tmuxName(name), "cat").CombinedOutput()
		if err != nil {
			t.Fatalf("escaped new-session %q: %v: %s", name, err, out)
		}
		if got := strings.TrimSuffix(string(out), "\n"); got != name {
			t.Errorf("tmuxName(%q)=%q is stored %q (raw stored as typed: %v)", name, tmuxName(name), got, rawOK)
		}
	}
}
