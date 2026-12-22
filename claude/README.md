# Notes for Claude

Not linked from the human docs.

- The repo is private now and will be public later. Keep it generic: no lab domains, addresses, host names or
  sign-in group names. Those belong in the owner's nix-config.
- Docs are in simplified English (ASD-STE100 style): short active sentences, tables, numbered steps, no em dashes.
- Tests follow `docs/testing.md`. Do not pin literal look or layout values to kill a mutant.
- UI work follows `design/README.md`: board first, owner approval, then code.
- The design canvas is a claude.ai artifact named "Switchboard portal redesign". Do not put its link, or any
  claude.ai session link, in the repo.
- Parallel agents each own a disjoint set of packages. Shared contracts are read-only unless the owner agrees first:
  exported APIs that other packages use, config formats and `docs/design.md` decisions (`docs/developer-guide.md`,
  section 14).
