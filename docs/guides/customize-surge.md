# Customize Surge

Surge can be customized from the TUI or by editing files in its configuration
directory.

## Change settings

Open the settings interface in the TUI, or use the `config` command:

```bash
surge config
surge config general.auto_resume true
surge config performance.stall_timeout default
```

`surge config open` opens the settings file in your configured editor. See the
[configuration reference](../SETTINGS.md) for valid paths, values, defaults,
and file locations.

## Change keybindings

Run `surge config keymap --write` to populate `keymap.json` with defaults, then
edit that file to change TUI shortcuts. Omitted bindings use the built-in
defaults, and an empty keys array disables a binding.

See [Keymap configuration](../SETTINGS.md#keymap-configuration) for the file
format and platform-specific path.

## Install a font

Surge bundles JetBrains Mono Nerd Font Mono, but the terminal emulator chooses
which font to display. Download `fonts.zip` from the latest release, install the
font on your operating system, then select `JetBrainsMono Nerd Font Mono` in
your terminal settings.

See [Font installation](../FONTS.md) for platform-specific steps.

## Create or install a theme

Place a `.toml` theme file in Surge's themes directory, or pass a path available
to the application. Theme lookup checks a direct path/current directory, a local
`themes/` directory, and then the global themes directory.

See [Custom themes](../THEMES.md) for the file format, palette mapping, and
adaptive light/dark themes.
