# Contributing

Thanks for helping with IOMux. Issues and pull requests are welcome.

## Before you start

Open an issue first for anything larger than a small fix, so we can agree on the approach. Security problems do not go in public issues; follow [SECURITY.md](SECURITY.md).

IOMux edits boot config and runs tools as root, so changes in `internal/bootcfg` get extra care: keep paths trusted, refuse symlinks, and say clearly what will change before it changes.

## Workflow

1. Fork the repository and create a short-lived branch from `main`, named `feat/<topic>`, `fix/<topic>` or `docs/<topic>`.
2. Keep the change focused, and add or update tests.
3. Run `make ci` (format check, vet, tests and builds for Linux and Windows). For dependency or security-sensitive changes also run `make security`.
4. Open a pull request into `main` and fill in the template.

You need Go 1.27 or newer. The GUI is built with Gio; on Linux it needs the usual Wayland and X11 development headers (see the build section of the README).

## Commits

Use [Conventional Commits](https://www.conventionalcommits.org): `feat:`, `fix:`, `docs:`, `chore:`, `test:`, `refactor:`.

## Licensing

IOMux is licensed under Apache 2.0. By contributing, you agree that your contribution is licensed under the same terms.
