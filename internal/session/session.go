// Package session is the data layer: it shells out to tmux and cp3, parses
// their output, and exposes a plain Session struct. It has no UI dependency.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Session is one tmux session with its working directory, the non-shell
// commands running in it, and its cp3 peer binding when the cwd has one.
type Session struct {
	ID       string // tmux session id ("$3") as listed; actions resolve the name again, since a restarted server reuses ids
	Name     string
	Created  time.Time
	Activity time.Time
	Attached bool
	Windows  int
	// Host is the ssh alias this session lives on; "" for local. Local is the
	// unlabelled default, so a local-only user never sees a location column.
	Host string
	// LastAttached is when a client last switched into this session, zero if
	// never. The list is ordered by it, not by Activity: an agent produces
	// output constantly and would reshuffle the list under the cursor.
	LastAttached time.Time
	CWD          string
	Apps         []string   // distinct non-shell commands, first-seen order
	Agent        bool       // Apps includes an AI coding agent (see IsAgentApp)
	State        AgentState // the agent's live activity; StateNone if !Agent

	// PeerUp is whether this session's cwd joins to a cp3 peer that is up.
	PeerUp bool

	// PeerName is the cwd-matched peer's name or, when down, the name in the
	// workspace's marker file. "" when the workspace is not a peer workspace.
	PeerName string

	// ViewHost and ViewSession say a pane of this session is an ssh attachment
	// to ViewSession on ViewHost: the tags sessui put on that pane when it
	// opened it (see openView). Merge folds such a session into the far
	// session's row. On a row from another machine they say the same about
	// that machine: its window onto somewhere else, not a session of its own.
	ViewHost, ViewSession string

	// OwedMail is whether PeerName has unread cp3 mail, live or not.
	OwedMail bool

	// PeerSummary is the peer's own authored cp3 summary, preferred over
	// Summary because a summary the peer chose beats a scraped title.
	PeerSummary string

	// Summary is the agent pane's title with its marker stripped, "" when the
	// title is a shell prompt or merely echoes the session or peer name.
	Summary string

	// WorkingVerb and WorkingElapsed are the agent's live status ("Concocting",
	// "4m 34s"); empty unless State is StateWorking and the capture matched.
	WorkingVerb    string
	WorkingElapsed string

	// Notice is what a session in StateNotify is waiting for, in its program's
	// own words ("approve Bash: make install"). "" when it only rang the bell.
	Notice string

	// reported is the state a program in this session reported about itself
	// (see reported), "" when none did. It outranks anything read off the
	// screen.
	reported string
}

// IsPeer reports whether this session is a live cp3 peer workspace.
func (s Session) IsPeer() bool { return s.PeerUp }

// AgentExited reports a known peer workspace whose agent is not live: a
// session left behind after the agent exited, or a peer not reopened yet.
func (s Session) AgentExited() bool { return s.PeerName != "" && !s.PeerUp }

// EffectiveSummary is what the status column shows: the peer's own summary
// when it has one, else the pane-title Summary, else "".
func (s Session) EffectiveSummary() string {
	if s.PeerSummary != "" {
		return s.PeerSummary
	}
	return s.Summary
}

var shellCommands = map[string]bool{
	"bash": true, "zsh": true, "fish": true, "sh": true,
}

const (
	// Records are "|"-separated with the one free-text field LAST, read with
	// a bounded SplitN, so nothing a user typed can split a record: a session
	// called "a|b" used to vanish from the list. Panes name their session by
	// tmux's own id for the same reason. A control-character separator would
	// be simpler and does not survive: tmux 3.4 prints one as "\037" and 3.8,
	// without a UTF-8 locale, as "_".
	sessionFormat = "#{session_id}|#{session_created}|#{session_activity}|#{session_attached}|#{session_windows}|#{session_last_attached}|#{session_name}"
	// pane_height is carried so agent panes can be captured in one batch: see
	// capturePanes.
	// ponytail: a working directory containing "|" spills into the title of
	// that one pane. A second record type per pane would fix it; nothing has
	// asked for it.
	//
	// pane_program_state and pane_program_message are what the program itself
	// told the terminal with OSC 7501 (tmux 3.9): idle, working, done, blocked
	// or error, and one line saying what for. An older tmux expands both to
	// nothing, which reads as "did not say". The message is free text, so its
	// pipes are swapped out before it can split the record.
	//
	// The two tags are what make a pane a view (see openView); every other
	// pane expands them to nothing. Their pipes are swapped out like the
	// message's, and tagText is the same swap for a name they are compared to.
	paneFormat = "#{session_id}|#{window_active}|#{pane_active}|#{window_bell_flag}|#{pane_id}|#{pane_height}|#{pane_program_state}|#{s/[|]/¦/:pane_program_message}|#{s/[|]/¦/:" + tagHost + "}|#{s/[|]/¦/:" + tagSession + "}|#{pane_current_command}|#{pane_current_path}|#{pane_title}"

	// capturePaneLines is how much of an agent pane's tail is read to tell
	// Working from Idle.
	capturePaneLines = 20
)

// List builds the current session list from tmux and, best-effort, cp3,
// excluding the session the caller is attached to.
func List() ([]Session, error) {
	reading, err := readTmux(lastPanes.get())
	if err != nil {
		return nil, err
	}
	sessions, agentPane := Build(reading.sessOut, reading.paneOut, roster.get(), reading.current)
	classifyAgents(sessions, agentPane, reading.captures)
	return sessions, nil
}

// ListFast is List without the parts that can lag: no cp3 roster, no pane
// captures. It paints rows in the time tmux takes; List fills in the rest
// behind it. Peer and agent state are absent until then, which is honest:
// unknown, not zero.
func ListFast() ([]Session, error) {
	reading, err := readTmux(nil)
	if err != nil {
		return nil, err
	}
	sessions, _ := Build(reading.sessOut, reading.paneOut, peerFleet{}, reading.current)
	return sessions, nil
}

// here is the far session the client was looking at through a view at the
// last read, zero when it was in an ordinary session. The list already leaves
// out the session the client is in; Merge leaves out this one for the same
// reason.
var here atomic.Pointer[view]

// tmuxReading is one read of the tmux server: everything a list build needs
// from it, out of one process.
type tmuxReading struct {
	current  string
	sessOut  string
	paneOut  string
	captures map[string]string // by pane id; nil when none were asked for, or the batch did not add up
}

// readTmux asks tmux for the attached client's session, every session, every
// pane and — speculatively — the contents of the panes the PREVIOUS build
// read, in a SINGLE invocation. tmux chains commands with `;` and prints their
// results in order; the process spawn and socket round trip dominate, so one
// chained call costs what its first command costs.
//
// The speculation is what keeps a refresh at one process rather than two: an
// agent pane cannot be named before the pane list comes back, so the last
// build's panes are read on the assumption the list has not changed, which on
// a settled session list is exactly right. A wrong guess costs one extra call
// for the panes that were missed, never a wrong answer — and it cannot corrupt
// the session list, because every session and pane record is printed before
// the first capture runs. A pane that closes mid-call truncates only the
// captures after it, which the height arithmetic then rejects wholesale.
// popupClient is the client tty that opened this popup, expanded by
// sessui.tmux when the key was pressed. Inside a popup, tmux's own default
// client is whichever client was active most recently on the server, so a
// second attached client typing during a cold ssh would otherwise steal the
// switch and leave the caller behind.
func popupClient() string { return strings.TrimSpace(os.Getenv("SESSUI_CLIENT")) }

func switchClientArgs(target string) []string {
	if c := popupClient(); c != "" {
		return []string{"switch-client", "-c", c, "-t", target}
	}
	return []string{"switch-client", "-t", target}
}

func readTmux(speculate []agentPaneRef) (tmuxReading, error) {
	var clientFlags []string
	if c := popupClient(); c != "" {
		clientFlags = []string{"-c", c, "-t", c}
	}
	display := func(format string) []string {
		return append(append([]string{"display-message"}, clientFlags...), "-p", format)
	}
	args := append(display("#{client_session}"), ";")
	// Only with a client: without one tmux answers for whichever session
	// it likes best, and that far session would go missing from the list.
	args = append(args, display("#{?client_session,#{"+tagHost+"}|#{"+tagSession+"},}")...)
	args = append(args, ";",
		"display-message", "-p", listMarkerSessions, ";",
		"list-sessions", "-F", sessionFormat, ";",
		"display-message", "-p", listMarkerPanes, ";",
		"list-panes", "-a", "-F", paneFormat,
	)
	if len(speculate) > 0 {
		args = append(args, ";", "display-message", "-p", listMarkerCaptures)
		for _, ref := range speculate {
			args = append(args, ";", "capture-pane", "-p", "-t", ref.ID)
		}
	}

	// Partial output is an ordinary outcome here, not a failure: a chained
	// command stops at its first error, and a speculated pane may have closed
	// since the last build — tmux then exits non-zero having already printed
	// every session and every pane. Discarding that would be worse than
	// useless. The build would not get far enough to forget the dead pane, so
	// every refresh after it would fail the same way, forever.
	out, runErr := runTmuxPartial(args...)
	if out == "" && noServer(runErr) {
		return tmuxReading{}, nil // nothing running is an empty list, not a fault
	}

	current, rest, ok := strings.Cut(out, "\n"+listMarkerSessions+"\n")
	if !ok {
		return tmuxReading{}, errors.Join(errors.New("tmux batch: session marker missing"), runErr)
	}
	sessOut, rest, ok := strings.Cut(rest, listMarkerPanes+"\n")
	if !ok {
		return tmuxReading{}, errors.Join(errors.New("tmux batch: pane marker missing"), runErr)
	}

	current, tags, _ := strings.Cut(current, "\n")
	host, far, _ := strings.Cut(strings.TrimSuffix(tags, "\n"), "|")
	here.Store(&view{host: host, session: tagText(far)})
	reading := tmuxReading{current: strings.TrimSuffix(current, "\n"), sessOut: sessOut, paneOut: rest}
	if len(speculate) > 0 {
		// The marker is printed before the first capture runs, so the panes end
		// where it appears whether or not the captures that follow survived.
		paneOut, capOut, ok := strings.Cut(rest, listMarkerCaptures+"\n")
		if !ok {
			paneOut, _, _ = strings.Cut(rest, listMarkerCaptures)
		}
		reading.paneOut = paneOut
		if captures, ok := splitCaptures(capOut, speculate, capturePaneLines); ok {
			reading.captures = captures
		}
	}
	return reading, nil
}

// noServer reports tmux saying there is nothing to connect to, in the two
// ways its client says it: "no server running on <socket>" for a socket
// nobody is listening on, "error connecting to <socket> (No such file or
// directory)" when there never was one. Anything else stays an error.
func noServer(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no server running") ||
		(strings.Contains(msg, "error connecting to") && strings.Contains(msg, "No such file or directory"))
}

// lastPanes is the pane set the previous build read: the basis for readTmux's
// speculative capture. Package state because List is a package function, and
// safe to be: a stale guess costs one extra tmux call, never a wrong row.
var lastPanes paneMemory

type paneMemory struct {
	mu   sync.Mutex
	refs []agentPaneRef
}

func (p *paneMemory) get() []agentPaneRef {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refs
}

func (p *paneMemory) put(refs []agentPaneRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refs = refs
}

// Markers separating the outputs of the batched call. They contain no "|", so
// they cannot be mistaken for a record, and no pane content follows a marker
// that a record could be read out of.
const (
	listMarkerSessions = "@@sessui-sessions@@"
	listMarkerPanes    = "@@sessui-panes@@"
	listMarkerCaptures = "@@sessui-captures@@"
)

// classifyAgents tells Working from Idle for every agent session.
//
// have holds whatever the tmux read already captured speculatively; only the
// panes it does not cover are read again. On a settled session list that is
// none of them, which is the point.
func classifyAgents(sessions []Session, agentPane map[string]agentPaneRef, have map[string]string) {
	refs := make([]agentPaneRef, 0, len(sessions))
	row := make(map[string]int, len(sessions))
	for i := range sessions {
		s := &sessions[i]
		// An agent that says it is at rest is believed: its scrollback can hold
		// every shape a working pane has.
		if !s.Agent || s.State == StateNotify || s.reported == "idle" || s.reported == "done" {
			continue
		}
		ref, ok := agentPane[s.Name]
		if !ok || ref.ID == "" {
			continue
		}
		refs = append(refs, ref)
		row[ref.ID] = i
	}

	// The speculation was split on the heights of the PREVIOUS build, so a pane
	// resized since then was cut at the wrong offset. The sum check in
	// splitCaptures catches that unless two panes resized by equal and opposite
	// amounts, which it cannot see; comparing the heights themselves can.
	priorHeight := make(map[string]int, len(refs))
	for _, ref := range lastPanes.get() {
		priorHeight[ref.ID] = ref.Height
	}
	lastPanes.put(refs)

	missing := make([]agentPaneRef, 0, len(refs))
	for _, ref := range refs {
		if _, ok := have[ref.ID]; !ok || priorHeight[ref.ID] != ref.Height {
			missing = append(missing, ref)
		}
	}
	captures := have
	if len(missing) > 0 {
		captures = make(map[string]string, len(refs))
		for id, capture := range have {
			captures[id] = capture
		}
		for id, capture := range capturePanes(missing, capturePaneLines) {
			captures[id] = capture
		}
	}

	for _, ref := range refs {
		s := &sessions[row[ref.ID]]
		capture := captures[ref.ID]
		s.State = Classify(true, false, capture)
		if s.reported == "working" {
			s.State = StateWorking // the screen is only read for the verb
		}
		if s.State == StateWorking {
			s.WorkingVerb, s.WorkingElapsed = extractWorkingStatus(capture)
		}
	}
}

// visible drops the characters of a reported message that draw nothing and
// can change how the text around them reads: direction overrides, zero-width
// marks. The protocol asks this of anything that shows a message outside the
// program's own terminal, and tmux passes them through.
// ponytail: all of Unicode's format class goes, so an emoji joined from
// several comes apart. Keep U+200D if a message ever needs one.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// peerFleet is what cp3 reported about the fleet.
//
// Reachable separates two facts a bare []peerRow cannot: a peer absent from a
// roster we received is down, but absent from a roster we never received is
// unknown. Treating the second as down tells a user without cp3 that their
// whole fleet is dead. The zero value is the honest default: not reachable.
type peerFleet struct {
	Rows      []peerRow
	Reachable bool
	// Machine is this machine as cp3 names it. A session only joins a peer
	// that runs here: the same path exists on every box that syncs a home
	// directory. "" (not known) joins by path alone.
	Machine string
}

// roster serves the cp3 fleet to every list build.
var roster peerCache

// peerCacheTTL is how long a fetched roster is served before a refresh is
// started behind it. Well under a human's notice of a peer going down, and far
// above the list's own refresh, which is the point.
const peerCacheTTL = 3 * time.Second

// peerCache keeps the last roster so that refreshing the list never waits on
// cp3 — a subprocess that costs more than every tmux read of a list build put
// together. Only a cold cache blocks; once there is something to show, a stale
// roster is served and replaced behind the caller.
//
// A failed fetch still counts as an attempt, so a missing or wedged cp3 is
// paid for once per TTL rather than on every refresh. The zero value is an
// empty cache that fetches on first use.
type peerCache struct {
	mu       sync.Mutex
	fleet    peerFleet
	attempt  time.Time
	fetching bool
}

func (c *peerCache) get() peerFleet {
	c.mu.Lock()
	cold := c.attempt.IsZero()
	refresh := !c.fetching && (cold || time.Since(c.attempt) > peerCacheTTL)
	if refresh {
		c.fetching = true
	}
	cached := c.fleet
	c.mu.Unlock()

	switch {
	case !refresh:
		return cached
	case cold:
		return c.store(fetchPeers()) // nothing to show yet, so wait for it once
	default:
		go c.store(fetchPeers())
		return cached
	}
}

func (c *peerCache) store(f peerFleet) peerFleet {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fleet, c.attempt, c.fetching = f, time.Now(), false
	return f
}

// fetchPeers is cp3's roster, best-effort: `cp3 peers --json`, then the older
// plain table for a cp3 that predates --json. Any failure yields the zero
// peerFleet; a cp3 error never reaches the user.
// A deadline because cp3 talks to a broker over the network: without one, a
// wedged broker holds the roster fetch — and the cold caller waiting on it —
// open forever. Generous against a healthy cp3, which answers in tens of
// milliseconds.
const peerTimeout = 2 * time.Second

// darwinLocalHostName queries LocalHostName on macOS; injectable for tests.
var darwinLocalHostName = func() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	bin := "/usr/sbin/scutil"
	if _, err := os.Stat(bin); err != nil {
		bin = "scutil"
	}
	cmd := exec.CommandContext(ctx, bin, "--get", "LocalHostName")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var osHostname = os.Hostname

// LocalMachine returns this box's canonical fleet name, matching cp3 0.8.2+:
// scutil LocalHostName on macOS when available, else os.Hostname.
var LocalMachine = sync.OnceValue(func() string {
	if runtime.GOOS == "darwin" {
		if n := darwinLocalHostName(); n != "" {
			return n
		}
	}
	h, _ := osHostname()
	return h
})

// sameMachine reports whether a peer record's machine name belongs to local.
// On macOS cp3 0.8.2+ records LocalHostName ("macbook1") while older or
// hostname-derived peers record "macbook1.local" or "Mac".
func sameMachine(recorded, local string) bool {
	if local == "" || recorded == "" {
		return true
	}
	trimLocal := func(s string) string { return strings.TrimSuffix(s, ".local") }
	if strings.EqualFold(recorded, local) || strings.EqualFold(trimLocal(recorded), trimLocal(local)) {
		return true
	}
	if strings.EqualFold(local, LocalMachine()) {
		if h, _ := osHostname(); h != "" {
			if strings.EqualFold(recorded, h) || strings.EqualFold(trimLocal(recorded), trimLocal(h)) {
				return true
			}
		}
	}
	return false
}

func fetchPeers() peerFleet {
	ctx, cancel := context.WithTimeout(context.Background(), peerTimeout)
	defer cancel()

	machine := LocalMachine()
	if out, err := exec.CommandContext(ctx, "cp3", "peers", "--json").Output(); err == nil {
		if rows, err := parsePeersJSON(string(out)); err == nil {
			return peerFleet{Rows: rows, Reachable: true, Machine: machine}
		}
	}
	if out, err := exec.CommandContext(ctx, "cp3", "peers").Output(); err == nil {
		return peerFleet{Rows: parsePeersPlain(string(out)), Reachable: true, Machine: machine}
	}
	return peerFleet{}
}

// runTmuxPartial runs tmux and hands back whatever it printed, error or not,
// so a caller that can use an incomplete answer gets to decide for itself. The
// error carries tmux's own words, which a chained command needs: the exit
// status alone does not say which link failed.
func runTmuxPartial(args ...string) (string, error) {
	var stdout, stderr strings.Builder
	cmd := tmuxRead(args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("tmux %s: %w: %s",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// tmuxRead is a tmux command whose output is parsed. -u makes tmux print
// names as they are: without a UTF-8 locale -- a non-interactive ssh has
// none -- "café" comes back as "caf_", a session that then cannot be found.
func tmuxRead(args ...string) *exec.Cmd {
	return exec.Command("tmux", append([]string{"-u"}, args...)...)
}

func runTmux(args ...string) (string, error) {
	out, err := tmuxRead(args...).Output()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// exact turns off tmux's pattern and prefix matching on a session name, but
// tmux still parses ".", ":" and a leading "$" in a target. Prefer a "$N"
// session id everywhere one is known; use exact only when no id can be known.
func exact(name string) string { return "=" + name }

// tmuxArg escapes a trailing ";" as "\;" so tmux's argv parser does not treat
// it as a command separator (a lone ";" fails and "foo;" drops the ";"). A
// name already ending in "\;" is escaped too, or tmux would read it as "a;".
func tmuxArg(s string) string {
	if strings.HasSuffix(s, ";") {
		return s[:len(s)-1] + `\;`
	}
	return s
}

// tmuxName is tmuxArg for a session name: new-session -s and rename-session
// expand formats in it, so "#{session_id}" became "$1" and "fix#S" "fix".
// tmux copies a run of "#" followed by "[" verbatim as a style, so those runs
// stay unchanged while every other run of "#" is doubled.
func tmuxName(s string) string {
	if !strings.ContainsRune(s, '#') {
		return tmuxArg(s)
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); {
		if s[i] != '#' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '#' {
			j++
		}
		b.WriteString(s[i:j])
		if j == len(s) || s[j] != '[' {
			b.WriteString(s[i:j])
		}
		i = j
	}
	return tmuxArg(b.String())
}

// lookupSessionID returns tmux's "$N" id for the local session with exact
// name, or "" when none matches. Listing avoids tmux's target parser.
func lookupSessionID(name string) (string, bool) {
	out, err := tmuxRead("list-sessions", "-F", "#{session_id}|#{session_name}").Output()
	if err != nil {
		return "", false
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if id, sname, ok := strings.Cut(line, "|"); ok && sname == name {
			return id, true
		}
	}
	return "", false
}

// resolveLocalTarget looks up the local session's "$N" id by exact name at
// action time, so an id cached before a server restart cannot hit another session.
func resolveLocalTarget(name string) (string, error) {
	if resolved, ok := lookupSessionID(name); ok {
		return resolved, nil
	}
	return "", fmt.Errorf("can't find session: %s", name)
}

// Switch makes tmux switch the client to the session, resolving its id by
// exact name at the moment of switching.
func Switch(name string) error {
	target, err := resolveLocalTarget(name)
	if err != nil {
		return logged("switch", err, "session", name)
	}
	return logged("switch", run("tmux", switchClientArgs(target)...), "session", name)
}

// duplicateSession extracts the stored session name from tmux's
// "duplicate session: <name>" error output.
func duplicateSession(out string) (string, bool) {
	line := lastLine(strings.TrimRight(out, "\r\n"))
	name, ok := strings.CutPrefix(line, "duplicate session: ")
	return name, ok && name != ""
}

// New creates a detached session named name and switches the client to it by
// the id creation printed: tmux may store the name rewritten, so looking it up
// again by name could miss the session just made. When tmux reports a
// duplicate session, it switches to the stored name tmux printed back.
func New(name string) error {
	out, err := tmuxRead("new-session", "-d", "-P", "-F", "#{session_id}", "-s", tmuxName(name)).CombinedOutput()
	if err != nil {
		if existing, ok := duplicateSession(string(out)); ok {
			return Switch(existing)
		}
		if msg := strings.TrimSpace(string(out)); msg != "" {
			err = fmt.Errorf("%w: %s", err, lastLine(msg))
		}
		return logged("new", err, "session", name)
	}
	id := lastLine(strings.TrimSpace(string(out)))
	return logged("switch", run("tmux", switchClientArgs(id)...), "session", name, "id", id)
}

// popupWidthOption is the tmux user option sessui.tmux reads to size the
// popup. It lives in tmux because tmux needs it before this binary runs.
const popupWidthOption = "@sessui-width"

// PopupWidth is the configured popup width, or 0 when unset or unreadable;
// the caller applies the default.
func PopupWidth() int {
	out, err := exec.Command("tmux", "show-option", "-gqv", popupWidthOption).Output()
	if err != nil {
		return 0
	}
	w, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return w
}

// SetPopupWidth stores the width for the next open.
func SetPopupWidth(w int) error {
	return exec.Command("tmux", "set-option", "-g", popupWidthOption, strconv.Itoa(w)).Run()
}

// Build is the pure parse-and-combine step, split from List so it can be
// exercised against captured output. It also returns each agent session's
// pane id, which List uses to target its captures.
func Build(sessOut, paneOut string, fleet peerFleet, current string) ([]Session, map[string]agentPaneRef) {
	metas := parseSessions(sessOut)
	names := make(map[string]string, len(metas))
	for _, m := range metas {
		names[m.id] = m.name
	}
	cwds, apps, bell, agentPane, titles, said, views := parsePanes(paneOut, names)
	peersByCWD, peersByName := indexPeers(fleet)

	sessions := make([]Session, 0, len(metas))
	for _, m := range metas {
		if m.name == current {
			continue
		}
		agent := hasAgentApp(apps[m.name])
		cwd := cwds[m.name]

		// The marker names this workspace's peer when cp3 has no row for its
		// cwd -- but only once cp3 has answered. See peerFleet.
		peerName := choosePeerForSession(fleet, cwd, m.name, peersByCWD)
		if peerName == "" && fleet.Reachable {
			peerName = peerMarkerName(cwd)
		}
		var peerSummary string
		var peerUp, owedMail bool
		if row, ok := peersByName[peerName]; ok && peerName != "" {
			peerUp = row.Up
			peerSummary = row.Summary
			owedMail = row.Pending > 0
		}

		state, notice := said[m.name].apply(agent, Classify(agent, bell[m.name], ""))

		sessions = append(sessions, Session{
			ID:           m.id,
			Name:         m.name,
			Created:      m.created,
			Activity:     m.activity,
			Attached:     m.attached,
			LastAttached: m.lastAttached,
			Windows:      m.windows,
			CWD:          cwd,
			ViewHost:     views[m.name].host,
			ViewSession:  views[m.name].session,
			Apps:         apps[m.name],
			Agent:        agent,
			State:        state,
			Notice:       notice,
			reported:     said[m.name].state,
			PeerUp:       peerUp,
			PeerName:     peerName,
			OwedMail:     owedMail,
			PeerSummary:  peerSummary,
			Summary:      agentSummary(titles[m.name], m.name, peerName, cwd),
		})
	}

	// Most recently attached first: the top row is the session you were in
	// before this one. Stable, so never-attached sessions keep tmux's order.
	slices.SortStableFunc(sessions, func(a, b Session) int {
		return b.LastAttached.Compare(a.LastAttached)
	})
	return sessions, agentPane
}

// peerRow is one entry from `cp3 peers --json`, or one adapted from the
// older plain table (see parsePeersPlain).
type peerRow struct {
	Name         string `json:"name"`
	Up           bool   `json:"up"`
	Pending      int    `json:"pending"`
	Machine      string `json:"machine,omitempty"`
	Runtime      string `json:"runtime,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
	Summary      string `json:"summary,omitempty"`
	LastMailSecs int    `json:"last_mail_secs,omitempty"`
}

// indexPeers builds Build's two lookups: cwd -> the first up peer at that
// cwd, so two peers sharing one (a name and its contested-name fallback)
// resolve to one; and name -> the full row.
func indexPeers(fleet peerFleet) (byCWD map[string]string, byName map[string]peerRow) {
	byCWD = map[string]string{}
	byName = map[string]peerRow{}
	for _, r := range fleet.Rows {
		if r.Up && r.Cwd != "" && sameMachine(r.Machine, fleet.Machine) {
			if _, ok := byCWD[r.Cwd]; !ok {
				byCWD[r.Cwd] = r.Name
			}
		}
		if _, ok := byName[r.Name]; !ok {
			byName[r.Name] = r
		}
	}
	return byCWD, byName
}

// choosePeerForSession resolves which live local peer at cwd belongs to
// sessionName when multiple runtimes share one workspace (e.g. "kbgen" and
// "kbgen-pi" in ~/projects/kbgen). Exact normalized name wins first, then a
// primary non-"-pi" peer, then byCWD[cwd].
func choosePeerForSession(fleet peerFleet, cwd, sessionName string, byCWD map[string]string) string {
	if cwd == "" {
		return ""
	}
	wantNorm := NormalizeName(sessionName)
	primary := ""
	for _, r := range fleet.Rows {
		if !r.Up || r.Cwd != cwd || !sameMachine(r.Machine, fleet.Machine) {
			continue
		}
		if NormalizeName(r.Name) == wantNorm {
			return r.Name
		}
		if primary == "" && r.Runtime != "pi" && !strings.HasSuffix(r.Name, "-pi") {
			primary = r.Name
		}
	}
	if primary != "" {
		return primary
	}
	return byCWD[cwd]
}

// parsePeersJSON parses `cp3 peers --json`: a JSON array of peers that are
// up or carry pending mail.
func parsePeersJSON(raw string) ([]peerRow, error) {
	var rows []peerRow
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// parsePeersPlain parses the older `cp3 peers` table ("AGENT MACHINE CWD"
// header, one row per line). It only ever lists live peers, so every row is
// Up with no pending or summary data.
func parsePeersPlain(raw string) []peerRow {
	var rows []peerRow
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	for i, line := range lines {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue // header or blank
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		row := peerRow{Name: f[0], Up: true, Machine: f[1]}
		if len(f) >= 3 {
			row.Cwd = f[2]
		}
		rows = append(rows, row)
	}
	return rows
}

// peerMarkers are the files a peer launcher drops in a workspace it creates,
// naming its peer after the agent exits: cp3's current name first, then the
// one from before its rename.
var peerMarkers = []string{".cp3-peer-name", ".claude-peers-agent"}

// peerMarkerName is the first line of a workspace's marker file -- the peer
// it was created for -- or "" when there is none.
func peerMarkerName(cwd string) string {
	if cwd == "" {
		return ""
	}
	for _, marker := range peerMarkers {
		if data, err := os.ReadFile(filepath.Join(cwd, marker)); err == nil {
			line, _, _ := strings.Cut(string(data), "\n")
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// agentTitleMarker is the prefix an agent sets on its pane title to carry a
// live summary of what it is doing; piTitleMarker is pi's "π - <topic> [- <dir>]".
const (
	agentTitleMarker = "✳ "
	piTitleMarker    = "π - "
)

// stripAgentTitleMarker strips the marker from a pane title, returning ""
// when it is absent: a shell prompt title is not a summary.
func stripAgentTitleMarker(title string) string {
	if s, ok := strings.CutPrefix(title, agentTitleMarker); ok {
		return strings.TrimSpace(s)
	}
	if s, ok := strings.CutPrefix(title, piTitleMarker); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// NormalizeName folds a name to a comparable form -- lowercase, spaces to
// hyphens -- so a title can be checked against a session or peer name
// regardless of casing or hyphen-vs-space style.
func NormalizeName(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), " ", "-")
}

// agentSummary turns a pane title into Session.Summary: "" when there is no
// marker, or when the text only echoes the session, peer, or workspace name.
func agentSummary(title, sessionName, peerName, cwd string) string {
	stripped := stripAgentTitleMarker(title)
	if stripped == "" {
		return ""
	}
	cwdBase := ""
	if cwd != "" && cwd != "/" {
		cwdBase = filepath.Base(cwd)
	}
	if strings.HasPrefix(title, piTitleMarker) {
		for _, tail := range []string{cwdBase, sessionName, strings.TrimSuffix(sessionName, "-pi"), peerName} {
			if tail != "" {
				if head, ok := strings.CutSuffix(stripped, " - "+tail); ok {
					stripped = strings.TrimSpace(head)
					break
				}
			}
		}
	}
	norm := NormalizeName(stripped)
	for _, echo := range []string{sessionName, strings.TrimSuffix(sessionName, "-pi"), peerName, cwdBase} {
		if echo != "" && norm == NormalizeName(echo) {
			return ""
		}
	}
	return stripped
}

func hasAgentApp(apps []string) bool {
	for _, a := range apps {
		if IsAgentApp(a) {
			return true
		}
	}
	return false
}

type sessionMeta struct {
	id           string // tmux's session id ("$3"): how a pane record names its session
	name         string
	created      time.Time
	activity     time.Time
	attached     bool
	windows      int
	lastAttached time.Time // zero when the session has never been attached
}

// parseSessions parses `tmux list-sessions -F sessionFormat`.
func parseSessions(raw string) []sessionMeta {
	metas := make([]sessionMeta, 0, strings.Count(raw, "\n"))
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "|", 7)
		if len(f) != 7 {
			continue
		}
		created, err1 := strconv.ParseInt(f[1], 10, 64)
		activity, err2 := strconv.ParseInt(f[2], 10, 64)
		windows, err3 := strconv.Atoi(f[4])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		// session_last_attached is empty for a session never attached, so it
		// is parsed leniently; treating it like the others would silently
		// drop those sessions.
		var lastAttached time.Time
		if ts, err := strconv.ParseInt(f[5], 10, 64); err == nil {
			lastAttached = time.Unix(ts, 0)
		}
		attached, _ := strconv.Atoi(f[3])
		metas = append(metas, sessionMeta{
			id:           f[0],
			name:         f[6],
			created:      time.Unix(created, 0),
			activity:     time.Unix(activity, 0),
			attached:     attached > 0,
			windows:      windows,
			lastAttached: lastAttached,
		})
	}
	return metas
}

// parsePanes parses `tmux list-panes -a -F paneFormat` into, per session:
// the cwd (active window's active pane, else the first seen), the distinct non-shell
// commands in first-seen order, whether any window's bell is set, and the
// agent pane's id and title -- the focused pane if it runs the agent, else
// the first agent pane seen -- the most urgent state any pane reported, and
// the far session a pane is a view of.
func parsePanes(raw string, names map[string]string) (cwds map[string]string, apps map[string][]string, bell map[string]bool, agentPane map[string]agentPaneRef, titles map[string]string, said map[string]reported, views map[string]view) {
	cwds = map[string]string{}
	apps = map[string][]string{}
	bell = map[string]bool{}
	agentPane = map[string]agentPaneRef{}
	titles = map[string]string{}
	said = map[string]reported{}
	views = map[string]view{}

	fallbackCWD := map[string]string{}
	activeCWD := map[string]bool{}
	seenApp := map[string]map[string]bool{}
	fallbackAgentPane := map[string]agentPaneRef{}
	fallbackAgentTitle := map[string]string{}

	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "|", 13)
		if len(f) != 13 {
			continue
		}
		name, ok := names[f[0]]
		if !ok {
			continue // a session created between the two listings; the next reload has it
		}
		windowActive, paneActive, bellFlag := f[1] == "1", f[2] == "1", f[3] == "1"
		cmd, path, title := canonicalCommand(f[10]), f[11], f[12]
		if _, ok := views[name]; !ok && f[8] != "" {
			views[name] = view{host: f[8], session: f[9]}
		}
		// A height that will not parse costs the batched capture, nothing else:
		// zero fails the batch's arithmetic and sends it down the per-pane path.
		// The row itself still carries this session's cwd, apps and agent, so
		// dropping it over a missing height would lose far more than it saved.
		height, _ := strconv.Atoi(f[5])
		ref := agentPaneRef{ID: f[4], Height: height}

		if _, ok := fallbackCWD[name]; !ok {
			fallbackCWD[name] = path
		}
		if windowActive && paneActive && !activeCWD[name] {
			cwds[name] = path
			activeCWD[name] = true
		}
		if bellFlag {
			bell[name] = true
		}
		// Every pane counts, not only the agent's own: a question waiting in a
		// split nobody is looking at is the one that gets missed.
		//
		// Except a pane back at its shell. tmux cannot see a program exit, so
		// one killed at a prompt leaves "blocked" behind for good, and the
		// session would blink at the top with nobody asking. The cost is an
		// agent run through `sh -c` without exec, which tmux also calls a shell.
		if !shellCommands[cmd] && urgency[f[6]] > urgency[said[name].state] {
			said[name] = reported{state: f[6], message: visible(f[7])}
		}

		if !shellCommands[cmd] {
			if seenApp[name] == nil {
				seenApp[name] = map[string]bool{}
			}
			if !seenApp[name][cmd] {
				seenApp[name][cmd] = true
				apps[name] = append(apps[name], cmd)
			}
		}

		if IsAgentApp(cmd) {
			if _, ok := fallbackAgentPane[name]; !ok {
				fallbackAgentPane[name] = ref
				fallbackAgentTitle[name] = title
			}
			if windowActive && paneActive {
				agentPane[name] = ref
				titles[name] = title
			}
		}
	}

	for name, path := range fallbackCWD {
		if _, ok := cwds[name]; !ok {
			cwds[name] = path
		}
	}
	for name, ref := range fallbackAgentPane {
		if _, ok := agentPane[name]; !ok {
			agentPane[name] = ref
			titles[name] = fallbackAgentTitle[name]
		}
	}

	return cwds, apps, bell, agentPane, titles, said, views
}

// humanizeDuration renders a span compactly: "now", "8s", "3m", "2h", "5d", "3w".
func humanizeDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return "now"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dw", int(d.Hours()/(24*7)))
	}
}

// Age humanizes how long ago a session was created.
func Age(created, now time.Time) string { return humanizeDuration(now.Sub(created)) }

// LastActive humanizes the time since last activity.
func LastActive(activity, now time.Time) string { return humanizeDuration(now.Sub(activity)) }

// AbbreviatePath renders path fish-style: $HOME collapses to "~" and every
// component but the last shortens to its first rune, so
// "/home/u/projects/work/app" becomes "~/p/w/app".
func AbbreviatePath(path, home string) string {
	if path == "" || path == "/" {
		return path
	}

	prefix, rest := "/", strings.TrimPrefix(path, "/")
	if home != "" && home != "/" {
		if path == home {
			return "~"
		}
		if strings.HasPrefix(path, home+"/") {
			prefix, rest = "~/", strings.TrimPrefix(path, home+"/")
		}
	}

	parts := strings.Split(rest, "/")
	for i, p := range parts {
		if i == len(parts)-1 || p == "" {
			continue
		}
		r := []rune(p)
		parts[i] = string(r[0])
	}
	return prefix + strings.Join(parts, "/")
}
