---
name: lorebook
description: Project memory through the lb command (lorebook). Use before changing code (lb context, lb search), after making a decision (lb add), when an area spec must change (lb edit), and before finishing (lb check). Never read files under .lorebook/ directly.
---

# lorebook: project memory

The memory of this project lives in a SQLite store and is exported to .lorebook/ for git. Agents read it in small chunks through `lb`, so the context stays small. People do not edit it by hand: you do, through `lb`. Every command takes `--json` and `-C <dir>`.

## Read

- `lb context <paths…> [--query "<topic>"] [--budget 1500]`: what to know before touching these files: the specs of their areas, the closest decisions, chunks found for the query. It never goes over the budget; "Did not fit" lists addresses you can `lb show`.
- `lb search <words…> [--kind decision] [--area a] [--all]`: chunks by word or word form; `--all` adds replaced records, `--pending` searches other branches.
- `lb show KEY` (short part and chunk list), `lb show KEY#n` (one chunk), `lb show KEY --full`.
- `lb area`, `lb area show <area>`, `lb list [--kind] [--area]`.
- `lb history KEY`, `lb stale` (records whose code changed after them).

## Write

- A decision is a choice someone could later ask "why?" about. One decision per record. Write it in plain, simple English: what was decided first, then why.
  `lb add --area <area> --title "<what was decided>" --text "<body>" [--why KEY] [--ref <path>] [--replaces KEY]`
  The first paragraph is the short part that context shows: make it stand alone.
- A decision that changes an earlier one replaces it (`--replaces d-NNNN`): never edit an old decision into a new meaning.
- The area spec is a list of bullets, each ending with the decisions behind it, `(decision 12)`. Change it with `lb show spec-<area>` (for the version) and `lb edit spec-<area> --base <version> --file -`.
- `lb edit KEY --base <version from lb show> …` changes a record; a stale base is refused (exit 5): read it again.
- Other kinds: logic (how something works), map (where things are), plan, doc. `lb add --kind <kind>`.
- Text from the person word for word: `--human`.

## Branches and finishing

- `lb status`: this branch's memory against main, conflict markers, numbers to move. After pulling main: `lb renumber`.
- `lb check` must say "memory ok" before you finish. Exit codes: 0 done, 2 bad arguments, 3 not found, 4 check found problems, 5 stale base, 6 refused by a rule, 7 owned by cm.

## Other repositories

- `[[include]]` in lorebook.toml makes another repository's memory searchable here as `name:KEY`; it is read only: write it with `lb -C <its folder>`.
- In a cm project memory belongs to cm (exit 7): write it with `cm memory add`.

## Cleaning and import

- Only when the person asks: `lb defrag --prompt` prints a cleaning task; `lb import --prompt` prints a task to bring existing documents into memory. Work on a branch of your own.
