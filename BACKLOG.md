# Backlog

Things that actually went wrong, or debt taken knowingly. Nothing speculative:
if there is no moment where it hurt, it does not belong here.

## Bugs seen

**A cold remote create can leave you behind.** Once, with every ssh connection
cold, `enter` on a new remote session created it on the host and made the local
proxy, but the switch did not land — the client stayed put. Warm, it is
reliable; it has not reproduced deliberately. Wants a harness that forces the
cold path repeatedly rather than another guess.

## Debt taken on purpose

**`hostTimeout` is a hardcoded 6s.** A genuinely distant host has no way to ask
for longer, and there is no evidence yet about what it should be — measure
before exposing it.

**The theme watcher is verified in a pane, not a popup.** Popups cannot be read
with `capture-pane`, so that half rests on the code path being identical rather
than on a measurement.

**View cleanup is reasoned, not tested.** Killing a remote session should end
its view here: the ssh exits, the pane closes, tmux drops the session with its
last window. That chain is argued in a comment and never actually watched.

**What a program reports needs a tmux that is not released yet.** tmux main
has carried OSC 7501 since 2026-11-12; 3.8 and older drop it, and there the
bell and the screen are all there is. It was run against a build of main with
Claude Code and pi. Codex, crush and the others that send it were not run.

**A finished turn reads as idle.** The protocol's `done` means the result is
ready and unseen. tmux keeps it until the program's next report, not until you
look, so it cannot yet mean "unread" and is shown as nothing.

## Worth considering

**Create on a machine you have not added yet.** Putting a session on another box
takes two steps today: watch it in `ctrl+e`, then create. The create bar only
offers watched hosts. Every machine discovery found could be offered there
instead — the cost is that picking one implies watching it.

**cp3 and the pane captures are still sequential.** `fetchPeers()` then
`classifyAgents()`. Concurrency would roughly halve the full load — but
`ListFast` already paints first, so nobody is waiting on this.

**A key bound by hand does not carry `SESSUI_NESTED`.** Only the binding
`sessui.tmux` makes says whether the client is inside another tmux, so a
hand-written `display-popup` binding gets no refusal and can still nest.

**A view opened before v0.4.18 is not known as one.** It has no tags, so it
lists as a local session beside the far session it shows, and opening that far
session again makes a second connection. Closing the old view ends it. Tagging
old views on first run would hide this for one upgrade.

**The far command has not been run under fish or nushell.** ssh hands it to
the far login shell. It is plain POSIX (`export`, `||`, `{ }`), which fish
does not accept in full. The local side no longer involves a shell at all.

**A leftover shell from tmux-resurrect stays until it is killed.** It is the
user's session and may hold work, so sessui opens the real view beside it
(`host/name-2`) and leaves it. Removing one whose every pane is an idle shell
would make the cleanup automatic.

**A prefix chord in a view is replayed, not passed through.** Checked for
keys (`prefix c`, `prefix d`, `prefix prefix`) on tmux 3.4 and 3.8. What `Any`
does with a mouse event that arrives right after the prefix is not checked.

**Connection multiplexing is enabled without asking.** `ControlMaster=auto` with
`ControlPersist=60s` is what makes the fan-out affordable, but it leaves an
authenticated socket alive for a minute. Mode 0600, owned by you, namespaced
`sessui-`, so on a single-user machine it is the trade `ControlPersist` always
makes. On a box where root is not you, it is a real widening that sessui makes
on the user's behalf. Documented in SECURITY.md; a config key to turn it off
would be better than a paragraph.
**A view can drift from its tag.** A session switch made on the far side
(`prefix (`, `)`, `L`, `w`, or the far sessui) moves the view's client, so the
row for `a` leads to a view now showing `b`. tmux has no way to pin a client to
a session. Seen 2026-11-28: a view of the Mac's `cad-guy` showing its `home`.
Not handled; binding those chords to this machine would close most of it.

## tmux 3.9 draws the popup as a floating pane

Seen on tmux next-3.9 (master, 2026-11-30): `display-popup` is a compatibility
command for a floating pane, and the options `popup-style`,
`popup-border-style` and `popup-border-lines` are gone. The key still opens
sessui and Esc closes it. Not checked there: that `transparent`, the solid
fill and `borderless` look as they do on 3.8, and what replaces a theme's
popup colours. A config that sets `popup-border-lines` errors on load.

