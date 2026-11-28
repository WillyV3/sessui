package session

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Log is where sessui says what it did and why it failed: one JSON object a
// line in $XDG_STATE_HOME/sessui/sessui.log (~/.local/state/sessui), local
// only, never sent anywhere. It discards until OpenLog runs, so tests and the
// plain-text modes write nothing.
var Log = slog.New(slog.NewJSONHandler(io.Discard, nil))

// logLimit is the size at which the log is moved aside to sessui.log.1: two
// files, about 2 MB at most, and the last one always readable.
const logLimit = 1 << 20

// LogPath is the log file, or "" when there is no home to keep it in.
func LogPath() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "sessui", "sessui.log")
}

// OpenLog points Log at the log file. A log that cannot be opened is not a
// reason to refuse to switch sessions: it stays discarding, and the error
// says why.
func OpenLog(version string) error {
	path := LogPath()
	if path == "" {
		return fmt.Errorf("no home directory for the log")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > logLimit {
		os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // session and host names: the user's own
	if err != nil {
		return err
	}
	// pid tells one run's lines from another's when two popups overlap.
	Log = slog.New(slog.NewJSONHandler(f, nil)).With("pid", os.Getpid())
	host, _ := os.Hostname()
	tmuxInfo, _ := tmuxRead("display-message", "-p", "#{version}|#{client_utf8}|#{client_termtype}|#{session_name}").Output()
	// The session name goes last: it is the one field that may hold a "|".
	fields := append(strings.SplitN(strings.TrimSpace(string(tmuxInfo)), "|", 4), "", "", "", "")
	tmuxVersion, utf8, client, session := fields[0], fields[1], fields[2], fields[3]
	Log.Info("start",
		"version", version,
		"host", host,
		"tmux", tmuxVersion,
		"session", session,
		"client", client, // what the terminal says it is; "tmux ..." means a view from another tmux
		"in_tmux", os.Getenv("TMUX") != "",
		"nested", nested(),
		// The client's, not this process's: a popup inherits the server's
		// environment, so LANG here says nothing about the terminal attached.
		"utf8", utf8 == "1",
	)
	return nil
}

// logged records an action and its outcome and hands the error back, so a
// call site reads `return logged("kill", err, "session", name)`.
func logged(op string, err error, attrs ...any) error {
	if err != nil {
		Log.Warn(op, append(attrs, "err", err.Error())...)
	} else {
		Log.Info(op, attrs...)
	}
	return err
}

// timed is logged with how long the action took, for the ones that cross
// the network.
func timed(op string, start time.Time, err error, attrs ...any) error {
	return logged(op, err, append(attrs, "ms", time.Since(start).Milliseconds())...)
}

// run is exec.Cmd.Run that keeps what the command printed on stderr in the
// error, since "exit status 1" alone says nothing in a log.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, lastLine(msg))
		}
	}
	return err
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
