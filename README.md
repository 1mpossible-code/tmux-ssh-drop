# tmux-ssh-drop

Move files between your terminal and an SSH host without interrupting the remote prompt. Drop a local screenshot to upload it, or use an optional local tmux shortcut to download a remote file.

**No Fish, Make, or remote installation required.** `ssh-drop` runs system OpenSSH and accepts a host, `user@host`, or an alias from `~/.ssh/config`. Existing SSH settings such as `IdentityAgent`, `ProxyJump`, and known-host checks still apply. Launch the connection through `ssh-drop`; it does not take over a plain `ssh` session that is already running.

## Quick start

On a Mac with Git, Go 1.26+, and system OpenSSH:

```sh
git clone https://github.com/1mpossible-code/tmux-ssh-drop.git
cd tmux-ssh-drop
go build -o bin/ssh-drop .
./bin/ssh-drop devbox
```

Here `devbox` is an example SSH alias: run `ssh-drop devbox` in place of `ssh devbox` when you want file transfers. The host needs a shell for uploads, and SFTP enabled for downloads. To attach to remote tmux directly:

```sh
./bin/ssh-drop devbox tmux new-session -A -s dev
```

This works from a regular terminal tab or local tmux. The helper preserves `TERM`. If a direct Ghostty tab reports `missing or unsuitable terminal: xterm-ghostty`, set `TERM=xterm-256color` for that invocation only.

## Upload

Drag a screenshot from Finder onto the SSH terminal, or paste one absolute local file path as a bracketed paste. Verified PNG, JPEG, GIF, and WebP files upload automatically. For other regular files, press `y` to upload or `n` to decline, without Enter. Confirmation is local: it appears in a tmux popup when possible, otherwise inline. If you decline, the original paste is kept.

When the remote tmux client and pane are still verified, tmux inserts the remote path into that exact pane without submitting it. If focus changes, the pane closes, or the target cannot be verified, the helper prints `Uploaded: /tmp/…` locally and pastes nothing. That fallback also works on hosts without tmux.

**Using PiG?** Attach to the remote tmux session where PiG is running, then drop a screenshot at its prompt. The helper replaces the manual upload-and-paste step, not PiG or any of its commands. PiG handles the attachment; you still press Enter yourself. No plugin is needed.

## Download via local tmux (optional)

Install the binary somewhere on your local tmux server’s `PATH`, for example:

```sh
mkdir -p "$HOME/.local/bin"
install -m 755 bin/ssh-drop "$HOME/.local/bin/ssh-drop"
```

Check `tmux list-keys -T prefix D` first. The included binding refuses to replace an existing one, including tmux’s stock `choose-client -Z`. If you want to repurpose `D`, save the old binding and run `tmux unbind-key -T prefix D` first. Then, from this checkout:

```sh
tmux source-file "$PWD/tmux/ssh-drop.conf"
```

To make it permanent, source that file by absolute path from your **local** tmux config. If you chose to replace a stock binding, also arrange to unbind it on startup before sourcing the shortcut.

In a pane started with `ssh-drop`, press **local Prefix → D**. Enter an absolute remote path or press Tab to complete it, then press Enter to download. Paths with spaces are supported; blank input cancels. The prompt stays local, uses the pane’s SSH alias, and saves one regular file to `~/Downloads` over SFTP. It never overwrites an existing file. If the original connection has closed or changed, the prompt cannot start a transfer.

## Fish integration (optional)

Fish users can opt in selected aliases so that `ssh devbox` launches `ssh-drop`. If `functions --details ssh` shows an existing function, review and merge it rather than replacing it. With `ssh-drop` on `PATH`:

```fish
mkdir -p ~/.config/fish/functions
cp -n fish/ssh.fish ~/.config/fish/functions/ssh.fish
set -U ssh_drop_hosts devbox
```

Only bare, interactive `ssh HOST` calls for allowlisted destinations are wrapped. SSH flags, remote commands, and noninteractive calls go to OpenSSH unchanged. Use `command ssh devbox` to bypass the wrapper at any time. Other shells can just run `ssh-drop` directly.

## Limits and cleanup

- Uploads are limited to 32 MiB and 30 seconds. Images above 25 million pixels require confirmation. Raw clipboard images, multiple files, and directories are not supported. A manually pasted path and a file drop can look identical.
- Pane verification errs on the side of showing the path, including when another client changes focus on the same tmux server or the remote socket is outside tmux’s standard directory. Input can queue during a transfer.
- Uploads create private `/tmp/ssh-drop.*` directories on the destination. Delete them when they’re no longer needed. An interrupted upload may leave a private partial copy.
- To uninstall, remove the `ssh-drop` binary. If you installed the Fish function, remove that file and run `functions --erase ssh` and `set -eU ssh_drop_hosts` in Fish. If you added the tmux shortcut, remove its `source-file` line and unbind `D` only if it still points to `ssh-drop`. Restore your previous binding if desired.

## Tests

```sh
go test -race ./...
go vet ./...
python3 tests/fish.py  # optional; requires Fish
```

The opt-in live regression uses scratch sessions and files on both hosts. It verifies that switching remote panes during an upload leaves the file on the host without pasting its path into either pane:

```sh
python3 tests/pinned-upload.py devbox ./bin/ssh-drop
```
