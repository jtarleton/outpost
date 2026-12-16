# Outpost

Pull a remote Drupal environment's **database, code and files** into a local
DDEV project, with a safety snapshot first and an accurate record of what is
local afterwards. Dev-only: `outpostd` runs inside the DDEV web container and
must never run in a hosted environment.

Design: [docs/design.md](docs/design.md).

## Status

Phase 1, steps 1–2 of 8 done: **config and validation**, **version probes**.

    outpostd config validate [-f .outpost.yml]
    outpostd config schema > outpost.schema.json

`.outpost.yml` is committed and secret-free. The loader refuses anything that
looks like a credential (AWS keys, GitHub tokens, bearer values, URLs with
passwords) and never echoes the value back. AWS access is by profile name only.

## Layout

    cmd/outpostd        CLI + (later) daemon
    internal/config     load, defaults merge, strict decode, pure Validate
    internal/probe      which commit is live (now, and at a backup time)
    schema              JSON Schema for .outpost.yml (embedded)

## Development

    go vet ./... && go test -race ./...
    go run honnef.co/go/tools/cmd/staticcheck@latest ./...
