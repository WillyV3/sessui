package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// hostTimeout bounds one host's fetch. A sleeping laptop drops the SYN rather
// than refusing it, so without this the fetch hangs until the kernel gives up.
const hostTimeout = 6 * time.Second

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

// controlPath starts the name of every multiplexing socket sessui makes. It
// is also how a proxy session is told from an ordinary one: see isProxy.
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
		// proxy session for a laptop that went to sleep stays in the list with
		// a live ssh behind it. 15s x 3 gives up after ~45s and the pane closes.
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto",
		"-o", controlPath + "%r@%h:%p",
		"-o", "ControlPersist=60s",
		alias,
	}
}

// Merge appends the watcher's cached remote sessions to a local list: local
// first, then remote grouped by host. Not one MRU sort across the whole list
// -- that would compare timestamps from different clocks and shuffle rows on
// skew. Reads the cache only, so it is safe on a render path.
func Merge(local []Session, w *Watcher, aliases []string) []Session {
	// A remote session already attached through a local proxy is one session,
	// not two rows; the remote row is the stale copy.
	attached := make(map[string]bool, len(local))
	for _, s := range local {
		attached[s.Name] = s.View()
	}
	// The list never offers the session you are in, and from inside a view
	// that is the far session itself.
	viewing := ""
	if p := here.Load(); p != nil {
		viewing = *p
	}
	out := local
	for _, h := range w.Snapshot(aliases) {
		for _, s := range h.Sessions {
			if proxy := ProxyName(h.Alias, s.Name); attached[proxy] || proxy == viewing {
				continue
			}
			out = append(out, s)
		}
	}
	return out
}

// ProxySep joins a host and a session name into the local proxy's name.
//
// Not ":": tmux accepts a session named "host:name" and then cannot target
// it, because ":" is its session:window separator.
const ProxySep = "/"

// ProxyName is the local session that holds an ssh attachment to a remote one.
func ProxyName(host, name string) string { return host + ProxySep + name }

// View reports whether a local session is a live view of a remote one: named
// like a proxy and running ssh. The name alone is not enough. tmux-resurrect
// brings a proxy back after a restart as a plain shell under the same name,
// and that shell must not stand in for the far session in the list.
func (s Session) View() bool {
	return s.Host == "" && strings.Contains(s.Name, ProxySep) && slices.Contains(s.Apps, "ssh")
}

// AttachRemote switches to a remote session by proxying it through a local one.
//
// tmux cannot switch a client across machines, so the attachment is wrapped
// in a local session. After that the row is an ordinary local session: every
// later switch is an instant switch-client with no special case in the UI.
// Idempotent: a second enter reuses the existing proxy.
func AttachRemote(host, name string) error {
	if nested() {
		return logged("attach-remote", refuseNested(), "host", host, "session", name)
	}
	proxy := ProxyName(host, name)
	switch {
	case !hasSession(proxy):
		if err := run("tmux", "new-session", "-d", "-s", proxy, proxyCommand(host, name)); err != nil {
			return logged("attach-remote", err, "host", host, "session", name)
		}
		Log.Info("attach-remote", "host", host, "session", name, "proxy", proxy)
	case !holdsProxy(proxy):
		// Not ours to kill, and switching to it would show a local shell
		// where the far session was asked for.
		err := fmt.Errorf("%s here is a local session, not a view of %s: kill or rename it, then open %s again", proxy, host, name)
		return logged("attach-remote", err, "host", host, "session", name)
	}
	return Switch(proxy)
}

// holdsProxy reports whether any pane of a local session is one of our ssh
// attachments. Wider than isProxy on purpose: a view with a local window in
// front is still the view to go back to, just not one to step aside in.
func holdsProxy(name string) bool {
	out, _ := tmuxRead("list-panes", "-s", "-t", exact(name)+":", "-F", "#{pane_start_command}").Output()
	return strings.Contains(string(out), controlPath)
}

// proxyCommand is what a proxy session runs: ssh, attached to the far session.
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
// tmux hands this to the user's default-shell, so it stays as plain as it
// was: one level of quoting, ";" and "$VAR". sh, bash and zsh split it the
// same way (checked). Wrapping it in sh -c would quote the quotes, and fish
// reads a backslash inside single quotes as an escape. fish itself has not
// been run against it.
func proxyCommand(host, name string) string {
	remote := remotePrelude + "tmux -u attach -t " + quote(exact(name))
	back := `tmux if-shell -t "$TMUX_PANE" -F '#{session_attached}' 'switch-client -l'`
	return "ssh " + strings.Join(sshArgs(host), " ") + " -t " + quote(remote) + "; " + back
}

// isProxy reports whether a local session is one of ours looking at a remote
// one. By what it runs, not by its name: anyone may call a session "box/api",
// and stepping aside in that would leave it with no prefix at all. A proxy
// the user has since opened a local window in reads as ordinary for the same
// reason, as long as that window is the one in front.
func isProxy(name string) bool {
	if !strings.Contains(name, ProxySep) {
		return false // the usual switch pays nothing for this
	}
	out, _ := tmuxRead("display-message", "-p", "-t", exact(name)+":", "#{pane_start_command}").Output()
	return strings.Contains(string(out), controlPath)
}

// proxyTable is a key table with nothing bound in it.
const proxyTable = "sessui-remote"

// stepAside is the tmux commands that take the local tmux out of the way in a
// proxy session, so the user is only ever talking to one tmux: the far one.
// No prefix and an empty key table send every key and click through, no
// status line leaves the far one as the only one, and detach-on-destroy off
// is the way back: detaching over there closes the proxy and lands the
// client on the session it was in before, still attached here.
//
// All of it is per session; nothing about the user's other sessions changes.
// What it costs: the local copy mode cannot be reached in a proxy, so copying
// there is the far tmux's, and reaches this machine's clipboard only when the
// local tmux has set-clipboard on.
func stepAside(proxy string) []string {
	target := exact(proxy) + ":" // set-option wants the colon to read "=name" as a session
	var args []string
	for _, o := range [][2]string{
		{"prefix", "None"}, {"prefix2", "None"}, {"key-table", proxyTable},
		{"status", "off"}, {"detach-on-destroy", "off"},
	} {
		if args != nil {
			args = append(args, ";")
		}
		args = append(args, "set-option", "-t", target, o[0], o[1])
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
// another tmux, which is what a proxy session on someone's own machine is.
// Opening a remote session from here would put a third tmux inside the
// second, or lead back to the machine the user is sitting at over two hops.
//
// The key binding says so (sessui.tmux): only it knows which client pressed
// the key, and one session can have a nested client and a direct one at once.
func nested() bool { return os.Getenv("SESSUI_NESTED") != "" }

// quote wraps a value for the shell tmux hands the command to.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// NewRemote creates a session on host and attaches to it. The session is
// created detached first, so it survives if the attach fails or the user
// backs out: a session that exists is recoverable.
func NewRemote(host, name string) error {
	if nested() {
		// before the ssh: do not leave a session behind that we then refuse to open
		return logged("new-remote", refuseNested(), "host", host, "session", name)
	}
	start := time.Now()
	// `new-session` fails when the name is taken, and "already there" is no
	// reason to refuse to take the user to it.
	remote := remotePrelude + "tmux has-session -t " + quote(exact(name)) + " 2>/dev/null || tmux new-session -d -s " + quote(name)
	if err := timed("new-remote", start, run("ssh", append(sshArgs(host), remote)...), "host", host, "session", name); err != nil {
		return err
	}
	return AttachRemote(host, name)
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
	err := run("ssh", append(sshArgs(host), remotePrelude+"tmux "+strings.Join(quoted, " "))...)
	return timed(args[0], start, err, "host", host, "args", args[1:])
}

// KillOn kills a session on host ("" = local). A killed remote session's
// local proxy needs no cleanup: its ssh exits, the pane closes, and tmux
// drops the session with its last window.
func KillOn(host, name string) error {
	return runOn(host, "kill-session", "-t", exact(name))
}

// RenameOn renames a session on host ("" = local).
func RenameOn(host, oldName, newName string) error {
	return runOn(host, "rename-session", "-t", exact(oldName), newName)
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
