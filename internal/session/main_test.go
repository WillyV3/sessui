package session

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// Private tmux servers read $XDG_CONFIG_HOME/tmux/tmux.conf and ~/.tmux.conf.
// Point both — and TMUX_TMPDIR — at an empty temp dir so tests never load the
// developer's config or reach the default tmux socket.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("/tmp", "sessui-session")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", dir)
	os.Setenv("XDG_CONFIG_HOME", dir)
	os.Setenv("TMUX_TMPDIR", dir)
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	// A cp3 stand-in that fails: the real one, finding no fleet config under
	// this HOME, starts a local network on :4222 and outlives the test run.
	bin := dir + "/bin"
	if err := os.Mkdir(bin, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(bin+"/cp3", []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	before := countEntr()
	code := m.Run()
	if leaked := countEntr() - before; leaked > 0 {
		fmt.Fprintf(os.Stderr, "tmux test servers leaked %d entr processes (a test server loaded a tmux config)\n", leaked)
		code = 1
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

func countEntr() int {
	out, err := exec.Command("pgrep", "-x", "entr").Output()
	if err != nil {
		return 0
	}
	return bytes.Count(out, []byte{'\n'})
}
