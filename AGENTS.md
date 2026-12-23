<!-- lorebook:begin -->
## Project memory (lorebook)

This project keeps its memory (decisions, area specs, logic, maps, plans) in lorebook. Read and write it only with `lb`; never open files under .lorebook/.

- Before work: `lb context <files you will change>` (add `--query "<topic>"`). Before you change behaviour: `lb search <words>`, then `lb show <KEY>` or `lb show <KEY>#<n>` for one chunk.
- After a decision (a choice someone could later ask "why?" about): `lb add --area <area> --title "…" --text "…"`, with `--why`, `--ref <path>`, `--replaces <KEY>` when it changes an earlier one; then a bullet in the area spec with `lb edit spec-<area> --base <version> …`.
- Branches: `lb status`; after a pull, `lb renumber`. Before you finish: `lb check` must say "memory ok".
- The lorebook skill has the details; `lb --help` lists every command.
<!-- lorebook:end -->

Run every development command from the root through `nix develop --no-update-lock-file . -c …` (`path:.` until tracked). Keep runtime state and secrets outside the flake. Use `lb context` before editing, `lb check` before finishing. For omp, mount only `o2ctl mcp mount gopls -- nix develop --no-update-lock-file . -c gopls mcp`.
