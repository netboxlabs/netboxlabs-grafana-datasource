## Project knowledge

This repository contains a **Grafana plugin**. You must Read @./.config/AGENTS/instructions.md before doing changes.

## Releases

Before tagging a release, follow the **Releasing** checklist in `CONTRIBUTING.md`: update the Grafana plugin SDK for Go to its latest release, and check the lockfile the way the plugin catalog does.

## Changelog

Only changes to the built plugin (`dist/`) get a `CHANGELOG.md` line. A dependency bump
confined to build and test tooling gets none; see **Pull requests** in `CONTRIBUTING.md`.
