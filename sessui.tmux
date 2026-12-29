#!/usr/bin/env bash
# sessui.tmux -- TPM entry point.
#
# Fetches the release binary for this checkout (no Go toolchain needed) and
# binds the session-switcher popup. Configure in tmux.conf, before `run '~/.tmux/plugins/tpm/tpm'`:
#
#   set -g @sessui-key    's'     # prefix + <key> opens it   (default: s)
#   set -g @sessui-width  '112'   # popup width               (default: 112 -- the table needs ~112)
#   set -g @sessui-height '26'    # popup height              (default: 26)
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$DIR/sessui"
REPO="https://github.com/WillyV3/sessui"

# tmux 3.7+: the popup only redraws live (spinners, counters, marquee) from
# 3.7 (issue 4920, in the 3.6b→3.7 changelog). Say so once at install.
# awk, not sort -V: BSD sort on macOS is not guaranteed to have -V.
tmux_version="$(tmux -V | sed 's/[^0-9.]//g')"
if ! printf '%s\n' "$tmux_version" | awk -F. '{ exit !($1 > 3 || ($1 == 3 && $2 >= 7)) }'; then
	tmux display-message "sessui: needs tmux 3.7+ (this is $tmux_version) — the popup will not redraw live"
fi

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

# fetch <tag>: put that release's binary for this machine at $BIN. An archive
# whose sha256 is not the one the release published is never unpacked.
fetch() {
	local arch name tmp ok=1
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) return 1 ;;
	esac
	name="sessui_$(uname -s | tr '[:upper:]' '[:lower:]')_$arch.tar.gz"
	tmp="$(mktemp -d)"
	# One && chain: errexit is off inside a tested subshell, so each step must
	# gate the next by hand or a failed checksum would still reach tar.
	(
		cd "$tmp" &&
			curl -fsSL -O "$REPO/releases/download/$1/$name" -O "$REPO/releases/download/$1/checksums.txt" &&
			grep " $name\$" checksums.txt >sum &&
			sha256 -c sum &&
			tar -xzf "$name" sessui
	) >/dev/null 2>&1 && mv "$tmp/sessui" "$BIN" && ok=0
	rm -rf "$tmp"
	return $ok
}

# The binary is the release this checkout is at, or the last one before it.
# Fetch it when the one on disk is another version: a fresh install, or after
# `prefix + U` pulled a newer tag. A failed update keeps the binary it had.
want="$(git -C "$DIR" describe --tags --abbrev=0 2>/dev/null || true)"
have="$("$BIN" -version 2>/dev/null || true)"
if [ -n "$want" ] && [ "$have" != "$want" ]; then
	fetch "$want" || true
fi
if [ ! -x "$BIN" ]; then
	# Bind nothing: a key that opens a popup onto a missing binary is worse
	# than a key that keeps doing what it did before.
	tmux display-message "sessui: could not install ${want:-a release} for $(uname -sm) (needs curl, tar and network) — $REPO/releases"
	exit 0
fi

opt() {
	local v
	v="$(tmux show-option -gqv "$1")"
	[ -n "$v" ] && echo "$v" || echo "$2"
}
key="$(opt @sessui-key s)"
height="$(opt @sessui-height 26)"

# smaller <a> <b>: a tmux format for the lesser of two numbers.
smaller() { printf '#{?#{e|<:%s,%s},%s,%s}' "$1" "$2" "$1" "$2"; }

# The popup is the size asked for, or the client's when that is smaller: tmux
# refuses a popup larger than the terminal, and an error is not a switcher.
#
# run-shell expands formats when the key is pressed, against the client that
# pressed it, which display-popup -w will not do for itself. So the width is
# read at OPEN time: a change made from sessui's own settings (which writes
# @sessui-width) applies on the very next prefix+key without re-sourcing
# tmux.conf. Height is bound once: there is no setting for it, by design.
width="$(smaller '#{client_width}' '#{?@sessui-width,#{@sessui-width},112}')"
#
# SESSUI_NESTED is set when the client that pressed the key is itself shown
# inside another tmux (a terminal says what it is, and tmux says "tmux"). From
# there sessui does not open remote sessions: see nested() in remote.go.
nested='#{?#{m:tmux*,#{client_termtype}},1,}'
#
# How the popup is filled and edged is chosen in ctrl+e and kept in
# config.json:
#
#   fill solid         the palette's background, so a light palette is
#                      readable on a dark terminal (the default)
#   fill transparent   the terminal's background
#   border on          tmux's own popup border, on the fill's background (the
#                      default)
#   border off         blank cells in the fill's style (padded), so the popup
#                      is one flush block
#
# tmux draws all of it and has to be told before the UI starts, so the binary
# is asked when the key is pressed: it reads config.json the way sessui does
# and prints the display-popup flags, and the shell splices them in. Nothing
# is copied anywhere, so a change in ctrl+e or by hand shows at the next open.
# It is handed tmux's popup-style and popup-border-style, expanded (E:), which
# only tmux knows. A binary without -popup-flags (an older release) prints
# nothing, which is tmux's own popup.
#
# display-popup -b, -s and -S are tmux 3.3+: before that the popup is bound
# exactly as it always was.
style=""
if printf '%s\n' "$tmux_version" | awk -F. '{ exit !($1 > 3 || ($1 == 3 && $2 >= 3)) }'; then
	style="\$('$BIN' -popup-flags '#{E:popup-style}' '#{E:popup-border-style}' 2>/dev/null) "
fi
popup="tmux display-popup -E ${style}-e 'SESSUI_NESTED=$nested' -e 'SESSUI_CLIENT=#{client_name}' -w '$width' -h '$(smaller '#{client_height}' "$height")' '$BIN'"

# In a view of a remote session this tmux has stepped aside: no prefix, and
# "sessui-remote" as the key table (stepAside in internal/session/remote.go).
# Session-level navigation stays on THIS machine so a far session switch
# cannot drift a view off its tag: prefix + $key opens this machine's list,
# and prefix + ( / ) / L / w switch sessions here. Every other prefix chord
# is handed to the far tmux as typed (send-keys with no key sends the key
# that ran it), so prefix d, prefix c and the rest belong to the far machine.
#
# Key tables are the server's, so views already open pick this up on reload.
# Emptied first: a prefix changed in tmux.conf must not leave the old one caught.
for table in sessui-remote sessui-remote-prefix sessui-remote-prefix2; do
	tmux unbind-key -a -T "$table" 2>/dev/null || true
done
for option in prefix prefix2; do
	chord="$(tmux show-options -gv "$option")"
	case "$chord" in None | '' | *"'"*) continue ;; esac
	tmux bind-key -T sessui-remote "$chord" switch-client -T "sessui-remote-$option"
	tmux bind-key -T "sessui-remote-$option" "$key" run-shell "$popup"
	tmux bind-key -T "sessui-remote-$option" '(' switch-client -p
	tmux bind-key -T "sessui-remote-$option" ')' switch-client -n
	tmux bind-key -T "sessui-remote-$option" 'L' switch-client -l
	tmux bind-key -T "sessui-remote-$option" 'w' choose-tree -Zs
	tmux bind-key -T "sessui-remote-$option" Any "send-keys '$chord' ; send-keys"
done

tmux bind-key "$key" run-shell "$popup"
