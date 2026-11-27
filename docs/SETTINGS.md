# Settings & Configuration

This document covers all configuration options available in Surge. For CLI commands and flags, see the [CLI reference](reference/cli.md).

## Settings screen

The TUI groups options into General, Downloads, Appearance, Network, Categories, Extension, and Advanced. Use the numbered tabs or left and right arrows to switch groups. The configuration file keeps its existing sections independently of these display groups. Deprecated `dial_hedge_count` is accepted for compatibility but is hidden from the settings screen.

## Configuration File

You can **access the settings in TUI** or configure them via the CLI tool `surge config`. 
If you prefer manual editing, you can modify the `settings.toml` file located in the application data directory:

- **Windows:** `%APPDATA%\surge\settings.toml`
- **macOS:** `~/Library/Application Support/surge/settings.toml`
- **Linux:** `~/.config/surge/settings.toml`

The `settings.toml` file expects a structure divided into `[general]`, `[network]`, `[performance]`, and `[categories]` sections. For example:

```toml
[general]
default_download_dir = "/path/to/downloads"
theme = 2

[network]
max_connections_per_host = 16

[performance]
max_task_retries = 5

[categories]
category_enabled = true
```

*Note: You do not need to specify all keys. Surge will automatically infer missing keys and use their internal default values.*

## Configuration Validation

Surge implements a self-healing configuration system to ensure the application remains stable even if the `settings.toml` file is manually edited with invalid values.

- **Range Enforcement**: Numeric values (like connection limits and concurrent downloads) are strictly enforced. If a value is set outside its safe operating range in the TOML file, Surge will automatically reset that specific field to its default value on startup while preserving your other valid settings.
- **Path Verification**: The default download directory is checked when loading settings. Category paths are preserved even when their directories are missing or unavailable. Surge creates category directories when a download needs them and reports creation or access failures for that download.
- **Syntactic Validation**: Proxy URLs and DNS server lists are validated for correct syntax.
- **Category Integrity**: If a custom category has an invalid regular expression pattern, it is automatically pruned from the active list to prevent engine crashes.
- **Corrupt TOML Fallback**: If the `settings.toml` file is completely unparseable, Surge will log a warning and start with all factory default settings for that session.
## Keymap Configuration

Surge allows you to customize your keyboard shortcuts by editing the `keymap.json` file located in the application config directory:

- **Windows:** `%APPDATA%\surge\keymap.json`
- **macOS:** `~/Library/Application Support/surge/keymap.json`
- **Linux:** `~/.config/surge/keymap.json`

Surge will automatically generate this file with all default keybindings (including Vim-style keys) on the first startup.

### Structure

The `keymap.json` file is structured into nested sections matching each TUI state (e.g., `dashboard`, `settings`, `file_picker`, etc.). Each binding consists of an array of key strings and a help description. For example:

```json
{
  "dashboard": {
    "Quit": {
      "keys": [
        "ctrl+c",
        "ctrl+q"
      ],
      "help": "quit"
    },
    "Up": {
      "keys": [
        "up",
        "k"
      ],
      "help": "up"
    }
  }
}
```

*Note: You do not need to specify all keys. Surge will automatically validate and fall back to internal defaults for any missing or invalid keybindings on startup.*

### Ambiguous Bindings & ForceQuit

By default, both `Quit` and `ForceQuit` in the dashboard bind `ctrl+c`. 
- **Quit** (`ctrl+c` or `ctrl+q`) initiates a graceful shutdown of all active download tasks, ensuring that progress and state are fully persisted before exiting the application.
- **ForceQuit** (`ctrl+c`) performs an immediate exit of the application without waiting for the graceful shutdown of the background download engine.

If you choose to customize these bindings, you can separate them (e.g. binding `Quit` exclusively to `ctrl+q` and `ForceQuit` exclusively to `ctrl+c`) to avoid any ambiguity during normal exit.

## Directory Structure

Surge follows OS conventions for storing its files. Below is a breakdown of every directory it uses and where to find it on each platform.

| Directory   | Purpose                           | Linux                        | macOS                                       | Windows                 |
| :---------- | :-------------------------------- | :--------------------------- | :------------------------------------------ | :---------------------- |
| **Config**  | `settings.toml`, `keymap.json`    | `~/.config/surge/`           | `~/Library/Application Support/surge/`      | `%APPDATA%\surge\`      |
| **State**   | Database (`surge.db`), auth token | `~/.local/state/surge/`      | `~/Library/Application Support/surge/`      | `%APPDATA%\surge\`      |
| **Logs**    | Timestamped `.log` files          | `~/.local/state/surge/logs/` | `~/Library/Application Support/surge/logs/` | `%APPDATA%\surge\logs\` |
| **Themes**  | Custom `.toml` theme files        | `~/.config/surge/themes/`    | `~/Library/Application Support/surge/themes/` | `%APPDATA%\surge\themes\` |
| **Runtime** | PID file, port file, lock         | `$XDG_RUNTIME_DIR/surge/`¹   | `$TMPDIR/surge-runtime/`                    | `%TEMP%\surge\`         |

> ¹ Falls back to `~/.local/state/surge/` when `$XDG_RUNTIME_DIR` is not set (e.g. Docker / headless).

> **Note:** On Linux, `$XDG_CONFIG_HOME` / `$XDG_STATE_HOME` are respected if set; the paths above show the defaults.

---

### General Settings

| Key                    | Type   | Description                                                                                        | Default |
| :--------------------- | :----- | :------------------------------------------------------------------------------------------------- | :------ |
| `default_download_dir` | string | Directory where new downloads are saved. If empty, defaults to `~/Downloads` or current directory. | `""`    |
| `allow_remote_open_actions` | bool | Allow `/open-file` and `/open-folder` API requests from remote clients. Keep disabled unless you trust your network and auth setup. | `false` |
| `warn_on_duplicate`    | bool   | Show a warning when adding a download that already exists in the list.                             | `true`  |
| `extension_prompt`     | bool   | Prompt for confirmation in the TUI when adding downloads via the browser extension.                | `false` |
| `auto_resume`          | bool   | Automatically resume paused downloads when Surge starts.                                           | `false` |
| `auto_start`           | bool   | Install the current user's Surge service and start it with that user's login session. (See [Run Surge as a service](guides/run-as-a-service.md)). | `false` |
| `skip_update_check`    | bool   | Disable automatic check for new versions on startup.                                               | `false` |
| `clipboard_monitor`    | bool   | Watch the system clipboard for URLs and prompt to download them.                                   | `true`  |
| `log_retention_count`  | int    | Number of recent log files to keep.                                                                | `5`     |

### Appearance Settings

These options are stored in the `[general]` section of the configuration file.

| Key | Type | Description | Default |
| :-- | :--- | :---------- | :------ |
| `theme`                | int    | UI Theme (0=Adaptive, 1=Light, 2=Dark).                                                            | `0`     |
| `theme_path`           | string | Path to a custom `.toml` color scheme or name of theme in the `themes` directory. See [THEMES.md](THEMES.md). | `""`    |
| `transparent_background` | bool | Use the terminal background throughout the TUI. Terminal transparency is configured in the terminal. | `false` |
| `live_speed_graph`     | bool   | Use live speed for graph instead of EMA smoothed speed.                                            | `false` |
| `show_speed_graph` | bool | Show the speed graph on the dashboard. | `true` |

### Connection Settings

| Key                        | Type   | Description                                                                                           | Default |
| :------------------------- | :----- | :---------------------------------------------------------------------------------------------------- | :------ |
| `max_connections_per_host` | int    | Maximum concurrent connections per download (1-64). High values may trigger server rate limits. | `16`    |
| `max_concurrent_downloads` | int    | Maximum concurrent transfers (requires restart). Slow transfers near the end and downloads finishing up can free their slots. | `3` |
| `slow_download_speed_kbps` | int    | Transfers averaging below this speed in kilobits per second can free their slot near the end. Set to 0 to disable. | `200` |
| `slow_download_final_percent` | int | Apply the speed cutoff during this final percentage of a transfer (0–100). Set to 0 to disable. | `5` |
| `global_rate_limit`        | string | Global speed limit across all downloads (e.g. `10 MB/s`, `0` or `∞` for unlimited).                   | `0`     |
| `default_download_rate_limit` | string | Default speed limit applied to new downloads (e.g. `5 MB/s`, `0` or `∞` for unlimited).            | `0`     |
| `max_concurrent_probes`    | int    | Maximum number of simultaneous server probes when many downloads are added at once (1-10). Requires restart. | `3`     |
| `user_agent`               | string | Custom User-Agent string for HTTP requests. Leave empty for default.                                  | `""`    |
| `proxy_url`                | string | HTTP/HTTPS proxy URL (e.g., `http://127.0.0.1:8080`). Leave empty to use system settings.             | `""`    |
| `bind_host`                | string | Address the HTTP API listens on: `0.0.0.0` (all interfaces) or `127.0.0.1` (this machine only). Requires restart. If the settings file cannot be read or the value is invalid, Surge refuses to start instead of listening on all interfaces. | `0.0.0.0` |
| `sequential_download`      | bool   | Download file pieces in strict order (Streaming Mode). Useful for previewing media but may be slower. | `false` |
| `min_chunk_size`           | int64  | Minimum size of a download chunk in bytes (e.g., `2097152` for 2MB).                                  | `2MB`   |
| `worker_buffer_size`       | int    | I/O buffer size per worker in bytes (e.g., `524288` for 512KB).                                       | `512KB` |
| `dial_hedge_count`         | int    | Deprecated and ignored; connection prewarming is no longer performed. | `4`     |

### Performance Settings

| Key                        | Type     | Description                                                                  | Default |
| :------------------------- | :------- | :--------------------------------------------------------------------------- | :------ |
| `max_task_retries`         | int      | Number of times to retry a failed chunk before giving up.                    | `3`     |
| `slow_worker_threshold`    | float    | Restart workers slower than this fraction of the mean speed (0.0-1.0).       | `0.3`   |
| `slow_worker_grace_period` | duration | Time to wait before checking a worker's speed (e.g., `5s`).                  | `5s`    |
| `stall_timeout`            | duration | Restart workers that haven't received data for this duration (e.g., `3s`).   | `3s`    |
| `speed_ema_alpha`          | float    | Exponential moving average smoothing factor for speed calculation (0.0-1.0, 0 disables smoothing). | `0.3`   |
| `adaptive_concurrency_interval` | duration | Share a learned host connection budget, halve it when throttled, and add one connection per interval of healthy byte progress. Set to `0` to preserve requested worker counts; shared server cooldowns still apply. | `0` |

### Category Settings

| Key                    | Type   | Description                                                                                              | Default |
| :--------------------- | :----- | :------------------------------------------------------------------------------------------------------- | :------ |
| `category_enabled`     | bool   | Enable automatic sorting of downloads into subfolders based on file type categories.                     | `false` |

### Category priority

Category rules are checked from top to bottom; the first matching rule determines the category and download path. In Settings → Categories, select a category and use Shift+Up / Shift+Down or Shift+K / Shift+J to change its priority. Save the order by closing Settings. Custom categories are added at the bottom and can be moved above broader rules.

Leave **Regex** blank to create a manual-only category. Automatic sorting skips
it, and you can still assign it from the dashboard category picker. In
`settings.toml`, use `pattern = ""` or omit the pattern.

### Settings shortcuts and confirmations

- `r` resets the selected setting after confirmation. It does not delete category rules.
- `Shift+R` resets all settings and category rules to defaults after confirmation. Custom keybindings are kept.
- `d` deletes the selected category rule after confirmation. Existing downloads and files are kept.

These dialogs initially select **Cancel**. Changes remain staged in Settings until you save and close it.

Category rows show their own shortcut help. Left/right tab switching is inactive while the category list is focused; use `1`–`7` to switch settings tabs. In a category editor, Tab/Down and Shift+Tab/Up move between fields. The `Reset`, `ResetAll`, and `DeleteCategory` bindings can be customized in the `settings` section of the keymap.

### Assigning a download category

The dashboard category picker saves an explicit assignment with the download,
including **Uncategorized**. Assignments survive restarts and are shared with
clients connected to the daemon.

After selecting a category, choose **Move file** or **Keep location**. Escape
returns to the picker without changing the assignment. The dialog shows the
category folder; Uncategorized uses the default download directory.

Completed files move immediately. Queued, downloading, paused, and failed
downloads keep their working files and resume data where they are; an approved
move happens after successful completion. Pending moves survive restarts.
Choosing Keep location cancels an earlier pending move.
While a file is moving, its status shows **Moving** and changes to that download
are temporarily disabled. Other downloads remain usable.

Existing destination files are never overwritten. If a deferred move fails, the
download remains completed at its original location and the activity log reports
the failure. Select the category again to retry the move.

### Post-download category commands

Open **Settings → Categories**, select a category, and press Enter to edit its
optional **Command** field. Leave it empty to skip processing. You can also set a
`post_download_command` in `settings.toml`. After a successful download and
any pending category move, Surge runs the selected category's command in the
file's final directory. `$d` is that directory and `$f` is the filename. For
example, use `7z x "$f" -aou` to extract archives; quote variables to
handle spaces. An explicit category assignment takes precedence over automatic
matching, and Uncategorized runs no command. Commands run through `sh` on
Unix and PowerShell on Windows, with the permissions and environment of the
Surge process. A command failure does not change the completed download's
status and is reported in the activity log.

While the command runs, the TUI displays an animated spinner with **Running
post-download hooks**. After it finishes, the download displays **Completed**.
File Details shows **Processing: Done**, or a red **Processing: Failed (exit
status 2)** for a command that exits with that status. The activity log records the exit status, but not stdout or stderr. Redirect
command output to a file to retain diagnostic details. Processing results
currently last for the running Surge session.

Commands run asynchronously and are
not retried; keep Surge running until they finish.
