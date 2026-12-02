# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.0.9] - 2026-12-02

- Fix weighted upstream selection, circuit recovery and failover for replayable requests.
- Default to 32 idle connections per upstream. Explicit connection pool settings take precedence.
- Batch API key usage timestamps every five seconds and flush remaining changes on graceful shutdown.
- Persist a verifier for newly created and rotated API keys so they continue working after restart. Rotation, revocation and deletion refresh the running proxy immediately.
- **Upgrade from 0.0.8 or earlier:** existing API key records that contain only a prefix require rotation. After upgrading, rotate each affected key in the admin UI, save the returned full key and update its clients. Full keys cannot be recovered from their prefixes.

## [0.0.8] - 2026-10-10

### Added
- Hosts profile deactivation and reapplication, with visible activation state and operation feedback.
- Filtered access log cleanup and expanded Chinese/English localization.

### Fixed
- Keep the previous Hosts activation state when writing the system hosts file fails.
- Restore the original hosts file when saving activation state fails.
- Distinguish the selected Hosts profile from the active profile and explain Windows write-permission errors.

## [0.0.5] - 2026-06-27

### Added
- System monitoring dashboard as homepage with CPU, memory, goroutines, and uptime
- Access log aggregate view with group-by and drill-down filtering
- Access log auto-cleanup with configurable retention period
- Manual log purge button in settings page
- Route name column in route directory table and access log entries
- Static file serving for routes
- Friendly 404 pages for unmatched routes
- Friendly 502 page for browser requests when backend is unreachable

### Changed
- Rewrite Windows installer to match Linux feature parity
- Redesign Select dropdown component
- Add UI spacing and progress bar component

### Fixed
- Resolve route name from router for old logs, add name uniqueness enforcement

### Docs
- Move design screenshots into docs/designs folder

## [0.0.4] - 2026-06-26

### Fixed
- Fix WebSocket proxy not forwarding request path to backend (always sent `GET /`)
- Apply StripPrefix and regex rewrite rules to WebSocket upgrade requests
- Apply custom request header rules to WebSocket connections

## [0.0.3] - 2026-06-26

### Fixed
- Add CAP_NET_BIND_SERVICE to systemd service for binding privileged ports (80/443)

## [0.0.2] - 2026-06-26

### Fixed
- Fix install.sh download URL to include `v` prefix in version tag
- Fix systemd service to use `--foreground` flag, preventing daemonization restart loop
- Fix default admin port reference from 3000 to 9000 in install scripts

## [0.0.1] - 2026-06-26

### Added
- Route management with Host + PathPrefix matching
- Authentication middleware (API Key, Bearer Token)
- Web UI for configuration
- Hot reload configuration
- SQLite storage with auto-migration
- Access logs with visualization
- Certificate management with local CA
- Multi-language support (English, Chinese)
- Per-route custom request/response header manipulation
- Configurable listen ports, HTTPS toggle
- CLI setup flow and dev tooling
- Cross-platform installation scripts (Linux, macOS, Windows)
- Docker support
- GitHub Actions CI/CD pipeline

[Unreleased]: https://github.com/pallyoung/auth-gate/compare/v0.0.5...HEAD
[0.0.5]: https://github.com/pallyoung/auth-gate/compare/v0.0.4...v0.0.5
[0.0.4]: https://github.com/pallyoung/auth-gate/compare/v0.0.3...v0.0.4
[0.0.3]: https://github.com/pallyoung/auth-gate/compare/v0.0.2...v0.0.3
[0.0.2]: https://github.com/pallyoung/auth-gate/compare/v0.0.1...v0.0.2
[0.0.1]: https://github.com/pallyoung/auth-gate/releases/tag/v0.0.1
