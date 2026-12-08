# claude-wrapper

> **Archived 2026-12-08.** The source lives in
> [**bborbe/claude-supervisor**](https://github.com/bborbe/claude-supervisor).

claude-wrapper's Go code — the daemon, the PreToolUse hook, the REST and MCP faces
— moved to [bborbe/claude-supervisor](https://github.com/bborbe/claude-supervisor)
on 2026-12-08. Releases and the Homebrew cask are cut there now.

The **binary name is unchanged**: the cask still installs `claude-wrapper`, and the
launchd job still runs `/opt/homebrew/bin/claude-wrapper -listen …`, so nothing on a
running machine needs to change. Only the source moved.

Nothing in this repository is built or released any more. Read
[claude-supervisor's README](https://github.com/bborbe/claude-supervisor/blob/master/README.md)
for the current documentation, and file issues and pull requests there.
