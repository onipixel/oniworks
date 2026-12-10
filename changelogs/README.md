# Changelogs

Each file in this folder documents changes for a specific version or milestone.

[CHANGELOG.md](../CHANGELOG.md) at the repository root is the authoritative summary; the
files here hold the detail for one version each.

`v1.0.0.md` describes the initial development release of 2026-04-28. The `v1.0.0` git
tag was cut later, on 2026-07-03; what it contains is in the root changelog.

## Naming Convention

```
v{MAJOR}.{MINOR}.{PATCH}.md     — stable releases
unreleased.md                   — work in progress, not yet versioned
```

## Format

Every entry should follow this structure:

```md
## [vX.Y.Z] — YYYY-MM-DD

### Added
- New features

### Fixed
- Bug fixes

### Changed
- Modifications to existing behaviour

### Removed
- Removed features or APIs
```
