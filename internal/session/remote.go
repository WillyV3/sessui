package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// hostTimeout bounds one host's ssh call. A sleeping laptop drops the SYN
// rather than refusing it, so without this the call hangs until the kernel
// gives up.
var hostTimeout = 6 * time.Second

// createTimeout bounds NewRemote's ssh call: with no far server running,
// new-session starts one and loads the far tmux.conf, which can take longer.
var createTimeout = 20 * time.Second

// errNoTmux is a reachable machine with no tmux, which is not an empty one.
var errNoTmux = errors.New("tmux not found on host")

// remoteMarker separates the two tmux outputs of one ssh round trip. Every
// line on either side is a pipe-delimited record; this contains no pipe.
const remoteMarker = "@@sessui@@"

// noTmuxMarker is printed when the far end has no tmux, so that case reads as
// the error it is instead of an empty server.
const noTmuxMarker = "@@sessui-no-tmux@@"

// remotePrelude puts Homebrew on PATH before running anything. A
// non-interactive ssh command sources no profile, and on macOS that leaves
// tmux unreachable: a Mac with sessions open reports none. Prepending beats
// `bash -lc` -- no shell startup, no dependence on how the profile is written.
const remotePrelude = `export PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; ` +
	`command -v tmux >/dev/null 2>&1 || { echo ` + noTmuxMarker + `; exit 0; }; `

// RemoteHost is one watched machine and the last thing seen on it. Err and
// Seen let a host that is asleep keep its row and say when it last answered.
type RemoteHost struct {
	Alias    string
	Sessions []Session
	Err      error
	Seen     time.Time
}

// Watcher caches what each host last reported. The zero value is ready to use.
//
// Snapshot is a map read and never touches the network, so a render can never
// block on a sleeping laptop. Refresh does the I/O and belongs in a goroutine.
type Watcher struct {
	mu    sync.RWMutex
	hosts map[string]RemoteHost
}

// Snapshot returns what is known, in the order given. A host never polled
// comes back zero-valued rather than missing, so the UI can show it as pending.
func (w *Watcher) Snapshot(aliases []string) []RemoteHost {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]RemoteHost, 0, len(aliases))
	for _, a := range aliases {
		h, ok := w.hosts[a]
		if !ok {
			h = RemoteHost{Alias: a}
		}
		out = append(out, h)
	}
	return out
}

// RefreshOne fetches a single host and updates the cache. It blocks for up to
// hostTimeout, so call it from a goroutine, never a render path. One host per
// call lets a caller report each answer as it lands instead of waiting on the
// slowest machine.
func (w *Watcher) RefreshOne(ctx context.Context, alias string) {
	w.store(fetchHost(ctx, alias))
}

// Refresh fetches every host concurrently and returns when all have answered.
func (w *Watcher) Refresh(ctx context.Context, aliases []string) {
	var wg sync.WaitGroup
	for _, alias := range aliases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.RefreshOne(ctx, alias)
		}()
	}
	wg.Wait()
}

func (w *Watcher) store(h RemoteHost) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hosts == nil {
		w.hosts = make(map[string]RemoteHost)
	}
	// A failed poll drops the host's sessions: the list is what you can switch
	// to, and a machine that just refused to answer is not that. Seen survives
	// so the UI can still say when it last answered.
	prev, had := w.hosts[h.Alias]
	if h.Err != nil {
		if had {
			h.Seen = prev.Seen
		}
		h.Sessions = nil
	}
	// Only a change is news: a poll runs every few seconds.
	switch was, now := errText(prev.Err), errText(h.Err); {
	case had && was == now:
	case now != "":
		Log.Warn("host", "host", h.Alias, "err", now)
	default:
		Log.Info("host", "host", h.Alias, "sessions", len(h.Sessions))
	}
	w.hosts[h.Alias] = h
}

// fetchHost runs both tmux queries in one ssh round trip; the marker splits
// them again here.
func fetchHost(ctx context.Context, alias string) RemoteHost {
	ctx, cancel := context.WithTimeout(ctx, hostTimeout)
	defer cancel()

	// The trailing `exit 0` is load-bearing: tmux exits 1 when no server is
	// running, which would report a healthy machine with no sessions as
	// unreachable. Reachability is what ssh says about the connection.
	remote := remotePrelude +
		"tmux -u list-sessions -F '" + sessionFormat + "' 2>/dev/null; " +
		"echo " + remoteMarker + "; " +
		"tmux -u list-panes -a -F '" + paneFormat + "' 2>/dev/null; exit 0"

	out, err := exec.CommandContext(ctx, "ssh", append(sshArgs(alias), remote)...).Output()
	if err != nil {
		return RemoteHost{Alias: alias, Err: hostErr(ctx, err)}
	}

	if strings.Contains(string(out), noTmuxMarker) {
		return RemoteHost{Alias: alias, Err: errNoTmux}
	}

	sessOut, paneOut, _ := strings.Cut(string(out), remoteMarker)
	// No peer roster and no current session: cp3 is local, and we are not
	// attached over there.
	sessions, _ := Build(sessOut, paneOut, peerFleet{}, "")
	for i := range sessions {
		sessions[i].Host = alias
	}
	return RemoteHost{Alias: alias, Sessions: sessions, Seen: time.Now()}
}

// hostErr says why a host did not answer, in ssh's own last words. The exit
// status is 255 for a mistyped name, a sleeping laptop and a captive portal
// alike; the line ssh printed is what tells them apart.
func hostErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("no answer in %v", hostTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		lines := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n")
		if last := strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), "ssh: "); last != "" {
			return errors.New(last)
		}
	}
	return err
}

// controlPath starts the name of every multiplexing socket sessui makes.
const controlPath = "ControlPath=~/.ssh/sessui-"

// sshArgs is the transport decision in one place: shell out to ssh rather
// than dial with a Go client, so ~/.ssh/config governs everything --
// ProxyJump, certificates, agent forwarding, Match, Include.
//
// ControlMaster is what makes a fan-out affordable: a cold connection costs
// ~385ms, a multiplexed one ~40ms.
func sshArgs(alias string) []string {
	return []string{
		"-o", "BatchMode=yes", // never prompt; a prompt in a popup is a hang
		"-o", "ConnectTimeout=3",
		// Without keepalives ssh waits on a dead TCP connection forever, and a
		// view of a laptop that went to sleep stays on the server with
		// a live ssh behind it. 15s x 3 gives up after ~45s and the pane closes.
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto",
		"-o", controlPath + "%r@%h:%p",
		"-o", "ControlPersist=60s",
		alias,
	}
}

// view is a far session, as the tags on a view's pane name it.
type view struct{ host, session string }

// The two tags on a pane that make it a view of a far session. They are the
// only record of it: nothing reads a session's name or its command to decide.
// A tag dies with its pane, so a shell that tmux-resurrect brings back under a
// view's old name is the ordinary local session it looks like.
const (
	tagHost    = "@sessui-host"
	tagSession = "@sessui-session"
)

// tagText is a session name as paneFormat prints a tag: with its pipes
// swapped out, so the name cannot split the record.
// ponytail: two far sessions that differ only in "|" against "¦" read as one.
func tagText(name string) string { return strings.ReplaceAll(name, "|", "¦") }

// Merge puts the watcher's cached remote sessions into a local list: local
// first, then remote grouped by host. Not one MRU sort across the whole list
// -- that would compare timestamps from different clocks and shuffle rows on
// skew. Reads the cache only, so it is safe on a render path.
//
// A far session with a view open here is one session, not two rows. The row is
// the far session, with what its own machine says about it, so a session reads
// the same before and after it is opened.
func Merge(local []Session, w *Watcher, aliases []string) []Session {
	hosts := w.Snapshot(aliases)
	far := map[view]Session{}
	for _, h := range hosts {
		for _, s := range h.Sessions {
			far[view{h.Alias, tagText(s.Name)}] = s
		}
	}

	open := map[view]bool{}
	out := make([]Session, 0, len(local))
	for _, s := range local {
		if s.ViewHost == "" {
			out = append(out, s)
			continue
		}
		v := view{s.ViewHost, s.ViewSession}
		if open[v] {
			continue
		}
		open[v] = true
		row, known := far[v]
		if !known {
			// Its machine has not answered, or the session was renamed over
			// there. The view is still the way in, so the row stays.
			row = Session{Name: s.ViewSession, Host: s.ViewHost, Created: s.Created, Activity: s.Activity, Windows: s.Windows}
		}
		out = append(out, row)
	}

	// The list never offers the session you are in, and from inside a view
	// that is the far session itself.
	var viewing view
	if p := here.Load(); p != nil {
		viewing = *p
	}
	for _, h := range hosts {
		for _, s := range h.Sessions {
			v := view{h.Alias, tagText(s.Name)}
			// A view on that machine is its window onto another one. Opening
			// it from here would be a view of a view, and can lead back here.
			if open[v] || v == viewing || s.ViewHost != "" {
				continue
			}
			out = append(out, s)
		}
	}
	return out
}

// viewLabel is the tmux name a new view is given, for tmux's own screens.
// Nothing reads it back. Without ":" and ".": tmux 3.4 rewrites both in a
// session name and 3.8 keeps a ":" it then cannot target.
func viewLabel(host, name string) string {
	return strings.NewReplacer(":", "_", ".", "_").Replace(host + "/" + name)
}

// viewAt is where a view is on this tmux server: targets, not names.
type viewAt struct {
	session string // tmux session id, "$3"
	pane    string // tmux pane id, "%7"
	front   bool   // the view's pane is the one a client lands on
}

// viewFormat lists every pane with its tags. The far name is last, so it may
// hold anything.
const viewFormat = "#{session_id}|#{pane_id}|#{window_active}#{pane_active}|#{" + tagHost + "}|#{" + tagSession + "}"

// findView is the view of host's session name on this server, zero when there
// is none.
func findView(host, name string) (viewAt, error) {
	out, err := tmuxRead("list-panes", "-a", "-F", viewFormat).Output()
	if err != nil {
		return viewAt{}, err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if f := strings.SplitN(line, "|", 5); len(f) == 5 && f[3] == host && f[4] == name {
			return viewAt{session: f[0], pane: f[1], front: f[2] == "11"}, nil
		}
	}
	return viewAt{}, nil
}

// openView starts a view of host's session name: a local session whose one
// pane is ssh attached to it, then tagged as that by the pane id creation
// printed. Not in the same call: tmux stores "\" as "\\" and expands "#{...}"
// in -s, so the new session's name cannot target it. A view that cannot be
// tagged is killed, since nothing would ever find it again.
//
// tmux cannot switch a client across machines; a local session wrapping the
// attachment is what makes a far session something switch-client can reach.
func openView(host, name, id string) (viewAt, error) {
	label := viewLabel(host, name)
	for n := 1; ; n++ {
		s := label
		if n > 1 {
			// The plain label is some other session's name, a shell
			// tmux-resurrect restored for one. It is not ours to move.
			s = fmt.Sprintf("%s-%d", label, n)
		}
		args := append([]string{"new-session", "-d", "-P", "-F", "#{session_id}|#{pane_id}", "-s", tmuxName(s)}, viewCommand(host, name, id)...)
		out, err := exec.Command("tmux", args...).CombinedOutput()
		text := strings.TrimSpace(string(out))
		if err != nil {
			if !strings.Contains(text, "duplicate session") || n == 9 {
				return viewAt{}, fmt.Errorf("%w: %s", err, lastLine(text))
			}
			continue
		}
		session, pane, _ := strings.Cut(lastLine(text), "|")
		// With no target the options would land on the caller's pane.
		tag := []string{"set-option", "-p", "-t", pane, tagHost, tmuxArg(host), ";", "set-option", "-p", "-t", pane, tagSession, tmuxArg(name)}
		if out, err := exec.Command("tmux", tag...).CombinedOutput(); err != nil {
			run("tmux", "kill-session", "-t", session)
			return viewAt{}, fmt.Errorf("%w: %s", err, lastLine(strings.TrimSpace(string(out))))
		}
		return viewAt{session: session, pane: pane, front: true}, nil
	}
}

// AttachRemote switches to a remote session through its view here, opening
// one first when there is none. Idempotent: a second enter reuses the view.
func AttachRemote(host, name string) error { return attachRemote(host, name, "") }

// attachRemote is AttachRemote with the far id new-session just printed, or
// "" to resolve name over there when the view's ssh starts.
func attachRemote(host, name, id string) error {
	if nested() {
		return logged("attach-remote", refuseNested(), "host", host, "session", name)
	}
	v, err := findView(host, name)
	if err == nil && v.session == "" {
		if v, err = openView(host, name, id); err == nil {
			Log.Info("attach-remote", "host", host, "session", name, "view", v.session)
		}
	}
	if err != nil {
		return logged("attach-remote", err, "host", host, "session", name)
	}
	args := []string{"switch-client", "-t", v.session}
	if v.front {
		// Every time, not only the first: it also covers a view whose
		// options something else reset.
		args = append(append(stepAside(v.session), ";"), args...)
	}
	return logged("switch", run("tmux", args...), "host", host, "session", name, "view", v.session)
}

// viewCommand is what a view's pane runs: ssh, attached to the far session.
//
// Separate arguments, which tmux runs as they are. The user's default-shell
// never sees them, so nothing here is quoted for it; only the far command is
// a string, for the far login shell.
//
// -u because ssh carries no locale here (no SendEnv by default, and a
// non-login shell on macOS sets none), and a tmux client that cannot tell its
// terminal is UTF-8 draws every non-ASCII character as "_". The terminal is
// the local tmux, which is.
//
// When ssh ends (a detach over there, the far session killed, the link
// dropped) the client looking at the view goes back to the session it came
// from. Left to itself tmux picks one (detach-on-destroy off), and which one
// depends on the version: 3.4 does not pick the last. Only when a client is
// attached here: with none, switch-client would move whichever client it
// found.
//
// id is the far session's id when new-session has just printed it, so it is
// fresh; "" resolves name by exact match over there when ssh starts.
func viewCommand(host, name, id string) []string {
	far := remotePrelude + remoteLookupID(name) +
		`[ -n "$id" ] || { printf "can't find session: %s\n" ` + quote(name) + ` >&2; exit 1; }; ` +
		`tmux -u attach -t "$id"`
	if id != "" {
		far = remotePrelude + "tmux -u attach -t " + quote(id)
	}
	back := `"$@"; tmux if-shell -t "$TMUX_PANE" -F '#{session_attached}' 'switch-client -l'`
	return append(append([]string{"sh", "-c", back, "sessui", "ssh"}, sshArgs(host)...), "-t", far)
}

// proxyTable is the key table a view uses: empty but for what sessui.tmux
// binds in it.
const proxyTable = "sessui-remote"

// stepAside is the tmux commands that take the local tmux out of the way in a
// view (session is its tmux id), so the user is only ever talking to one tmux: the far one.
// No prefix and an empty key table send every key and click through, no
// status line leaves the far one as the only one, and detach-on-destroy off
// is the way back: detaching over there closes the view and lands the
// client on the session it was in before, still attached here.
//
// All of it is per session; nothing about the user's other sessions changes.
// What it costs: the local copy mode cannot be reached in a view, so copying
// there is the far tmux's, and reaches this machine's clipboard only when the
// local tmux has set-clipboard on.
func stepAside(session string) []string {
	var args []string
	for _, o := range [][2]string{
		{"prefix", "None"}, {"prefix2", "None"}, {"key-table", proxyTable},
		{"status", "off"}, {"detach-on-destroy", "off"},
	} {
		if args != nil {
			args = append(args, ";")
		}
		args = append(args, "set-option", "-t", session, o[0], o[1])
	}
	return args
}

// errNested is why a remote row will not open from a view that is already
// inside another tmux.
var errNested = errors.New("this is a view from another tmux")

// refuseNested is errNested with the way out. This sessui runs in the far
// tmux, so the prefix it can read is the one the user has to press.
func refuseNested() error {
	prefix, _ := tmuxRead("show-options", "-gv", "prefix").Output()
	p := strings.TrimSpace(string(prefix))
	if p == "" || p == "None" {
		p = "prefix"
	}
	return fmt.Errorf("%w: %s then d goes back to your own machine, open it from there", errNested, p)
}

// nested reports whether the client that opened sessui is itself shown inside
// another tmux, which is what a view on someone's own machine is.
// Opening a remote session from here would put a third tmux inside the
// second, or lead back to the machine the user is sitting at over two hops.
//
// The key binding says so (sessui.tmux): only it knows which client pressed
// the key, and one session can have a nested client and a direct one at once.
func nested() bool { return os.Getenv("SESSUI_NESTED") != "" }

// quote wraps a value for the shell tmux hands the command to.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// runSSH runs remote on host bounded by limit so a sleeping machine cannot
// hang an action. WaitDelay bounds waiting on pipes inherited by a
// grandchild (such as a ControlMaster process).
func runSSH(host, remote string, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ssh", append(sshArgs(host), remote)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("no answer in %v", limit)
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			return string(out), nil
		}
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return string(out), fmt.Errorf("%w: %s", err, lastLine(msg))
		}
		return string(out), err
	}
	return string(out), nil
}

// remoteLookupID is a POSIX sh snippet that sets $id to the "$N" id of the
// session whose name equals name byte for byte, or empty when none matches.
// Splitting with parameter expansion avoids IFS='|' read stripping a trailing
// "|", and listing avoids tmux's ".", ":" and "$" target parser.
func remoteLookupID(name string) string {
	return `id=$(tmux -u list-sessions -F '#{session_id}|#{session_name}' 2>/dev/null | ` +
		`while IFS= read -r line; do i=${line%%|*}; s=${line#*|}; [ "$s" = ` + quote(name) + ` ] && { printf '%s\n' "$i"; break; }; done); `
}

// NewRemote creates a session on host and attaches to it. The session is
// created detached first, so it survives if the attach fails or the user
// backs out: a session that exists is recoverable.
//
// The view attaches to the id creation printed and is tagged with the name
// tmux stored: tmux may rewrite a name on creation, and the typed one would
// then find nothing.
func NewRemote(host, name string) error {
	if nested() {
		// before the ssh: do not leave a session behind that we then refuse to open
		return logged("new-remote", refuseNested(), "host", host, "session", name)
	}
	start := time.Now()
	// `new-session` fails when the name is taken, and "already there" is no
	// reason to refuse to take the user to it. Match exact name via
	// list-sessions instead of has-session -t, which parses ".", ":" and "$".
	remote := remotePrelude + remoteLookupID(name) +
		`[ -n "$id" ] && printf '%s|%s\n' "$id" ` + quote(name) + ` || tmux -u new-session -d -P -F '#{session_id}|#{session_name}' -s ` + quote(tmuxName(name))
	out, err := runSSH(host, remote, createTimeout)
	if err != nil {
		if existing, ok := duplicateSession(out); ok {
			timed("new-remote", start, nil, "host", host, "session", name, "stored", existing)
			return attachRemote(host, existing, "")
		}
		return timed("new-remote", start, err, "host", host, "session", name)
	}
	if strings.Contains(out, noTmuxMarker) {
		return timed("new-remote", start, errNoTmux, "host", host, "session", name)
	}
	trimmed := strings.TrimSuffix(out, "\n")
	lines := strings.Split(trimmed, "\n")
	var id, stored string
	for i := len(lines) - 1; i >= 0; i-- {
		if candID, candName, ok := strings.Cut(lines[i], "|"); ok && strings.HasPrefix(candID, "$") {
			id, stored = candID, candName
			break
		}
	}
	if id == "" {
		err = fmt.Errorf("new-session printed no session id: %q", lastLine(trimmed))
		return timed("new-remote", start, err, "host", host, "session", name)
	}
	timed("new-remote", start, nil, "host", host, "session", name, "stored", stored, "id", id)
	return attachRemote(host, stored, id)
}

// runOn executes a tmux command on host, or locally when host is "". Every
// action a row offers goes through here: it is the one place that decides
// which machine a row is on.
func runOn(host string, args ...string) error {
	start := time.Now()
	if host == "" {
		return logged(args[0], run("tmux", args...), "args", args[1:])
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quote(a)
	}
	_, err := runSSH(host, remotePrelude+"tmux "+strings.Join(quoted, " "), hostTimeout)
	return timed(args[0], start, err, "host", host, "args", args[1:])
}

// runOnTarget resolves name to its "$N" id on host at action time and runs
// cmd in one ssh round trip. Failing before acting prevents a stale id from
// hitting a different session after a server restart, and avoids "=name"
// fallback where tmux parses ".", ":" and "$".
func runOnTarget(host, name, op, cmd string) (string, error) {
	start := time.Now()
	remote := remotePrelude + remoteLookupID(name) +
		`[ -n "$id" ] || { printf "can't find session: %s\n" ` + quote(name) + ` >&2; exit 1; }; ` +
		cmd
	out, err := runSSH(host, remote, hostTimeout)
	if err == nil && strings.Contains(out, noTmuxMarker) {
		err = errNoTmux
	}
	return out, timed(op, start, err, "host", host, "session", name)
}

// KillOn kills a session on host ("" = local). A killed remote session's
// view here needs no cleanup: its ssh exits, the pane closes, and tmux drops
// the session with its last window.
func KillOn(host, name string) error {
	if host == "" {
		target, err := resolveLocalTarget(name)
		if err != nil {
			return logged("kill-session", err, "session", name)
		}
		return runOn("", "kill-session", "-t", target)
	}
	_, err := runOnTarget(host, name, "kill-session", `tmux kill-session -t "$id"`)
	return err
}

// RenameOn renames a session on host ("" = local) and returns the name tmux
// stored, which may differ from newName when tmux rewrites it. A view open on
// a far one stays attached to it through the rename, so its tag is told the
// stored name.
func RenameOn(host, oldName, newName string) (string, error) {
	if host == "" {
		target, err := resolveLocalTarget(oldName)
		if err != nil {
			return "", logged("rename-session", err, "session", oldName, "to", newName)
		}
		out, err := tmuxRead("rename-session", "-t", target, "--", tmuxName(newName),
			";", "display-message", "-p", "-t", target, "#{session_name}").CombinedOutput()
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				err = fmt.Errorf("%w: %s", err, lastLine(msg))
			}
			return "", logged("rename-session", err, "session", oldName, "to", newName)
		}
		stored := lastLine(strings.TrimSuffix(string(out), "\n"))
		if stored == "" {
			return "", logged("rename-session", errors.New("rename-session printed no session name"), "session", oldName, "to", newName)
		}
		return stored, logged("rename-session", nil, "session", oldName, "to", newName, "stored", stored)
	}
	out, err := runOnTarget(host, oldName, "rename-session",
		`tmux rename-session -t "$id" -- `+quote(tmuxName(newName))+
			` && tmux -u display-message -p -t "$id" '#{session_name}'`)
	if err != nil {
		return "", err
	}
	stored := lastLine(strings.TrimSuffix(out, "\n"))
	if stored == "" {
		return "", logged("rename-session", errors.New("rename-session printed no session name"), "host", host, "session", oldName, "to", newName)
	}
	if v, _ := findView(host, oldName); v.pane != "" {
		if err := logged("retag", run("tmux", "set-option", "-p", "-t", v.pane, tagSession, tmuxArg(stored)), "host", host, "session", stored); err != nil {
			return stored, err
		}
	}
	return stored, nil
}

// Forget drops one session from a host's cached list. The next poll is up to
// 15s away; an action we performed ourselves is the one case where the cache
// can be corrected without asking the network.
func (w *Watcher) Forget(alias, name string) {
	w.editSessions(alias, func(sessions []Session) []Session {
		kept := sessions[:0:0] // fresh backing array: Merge hands these out
		for _, s := range sessions {
			if s.Name != name {
				kept = append(kept, s)
			}
		}
		return kept
	})
}

// editSessions replaces one host's cached session list under the lock.
// RemoteHost is a value in the map, so the write-back is what makes an edit
// real; taking a func means a caller cannot forget it.
func (w *Watcher) editSessions(alias string, edit func([]Session) []Session) {
	w.mu.Lock()
	defer w.mu.Unlock()
	h, ok := w.hosts[alias]
	if !ok {
		return
	}
	h.Sessions = edit(h.Sessions)
	w.hosts[alias] = h
}

// RenameCached renames a session in a host's cached list, for the same reason
// Forget exists.
func (w *Watcher) RenameCached(alias, oldName, newName string) {
	w.editSessions(alias, func(sessions []Session) []Session {
		renamed := make([]Session, len(sessions))
		copy(renamed, sessions)
		for i := range renamed {
			if renamed[i].Name == oldName {
				renamed[i].Name = newName
			}
		}
		return renamed
	})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// CloseViews ends every view of host here: what taking it off the list means.
// Only the local window onto it goes; its sessions over there are untouched.
func CloseViews(host string) error {
	out, err := tmuxRead("list-panes", "-a", "-F", viewFormat).Output()
	if err != nil {
		return logged("close-views", err, "host", host)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if f := strings.SplitN(line, "|", 5); len(f) == 5 && f[3] == host {
			if err := run("tmux", "kill-session", "-t", f[0]); err != nil {
				return logged("close-views", err, "host", host, "view", f[0])
			}
			Log.Info("close-view", "host", host, "session", f[4], "view", f[0])
		}
	}
	return nil
}
