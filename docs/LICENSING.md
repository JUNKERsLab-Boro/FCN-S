# Licences of the release files

`scripts/licenses.py` finds out what went into each build, compares it with a register a person has reviewed ([`licenses/register.json`](../licenses/register.json)) and checks the finished archives.
**It is a tool against forgetting, not a legal opinion.** An SBOM, or a green check, does not show that every licence is complied with.

## What happens in CI

| Step | Where | Fails if |
|---|---|---|
| `collect` | after each of the four builds (amd64, arm64; with libdeflate = `release`, without = `nolibdeflate`) | a binary was built with other settings than registered; a module without licence file, a replaced module, a precompiled object or embedded data turns up; a linked C object belongs to no Debian package |
| `check` | `bundle` job | Go version, module, licence text, notice, sign of foreign code, C package, linked file or vendored file is new, changed, gone or not reviewed; a build is missing |
| `bundle` | `bundle` job | a binary is not the one looked at; a source archive is missing |
| `verify` | `bundle` job, again before publishing | see below |
| `licenses_test.py` | `bundle` job | one of its deliberate faults (texts, sources, checksums, SBOM, register) goes unnoticed |
| `gate` | before publishing only | a question is `unresolved`, or the owner has not approved exactly this register |

`verify` unpacks the archives and trusts only the register: checksums and list of files; the binaries' own build information against `BUILD-INFO.json` and the register; every licence text and notice
word for word; the SBOM's parts; parts said to be `absent` against the symbols; the Debian source packages against their `.dsc`; every compiled file of ours and of the modules in `fcns-source.tar.gz`.

## What is collected

Go version, `GOOS`, `GOARCH`, `CGO_ENABLED`, tags (from the toolchain and from the binary); modules with version and checksum; every compiled file of modules, standard library and own code with SHA-256;
the objects the linker took from C libraries (its map file), with their Debian packages; `LICENSE`, `COPYING`, `NOTICE`, `PATENTS`, `COPYRIGHT` files; comments with a copyright, permission or public domain notice;
comments that say code comes from elsewhere ("derived from", "ported from", ...).

## What it cannot find

These need a person; what is known stands under `manual` in the register.

- Code or data of others without any note of it. Go's Unicode tables are such a case, found by knowing it.
- Notes in words the search does not know. The first version missed five, found by reading about 300 comments with looser words.
- Whether a notice is true, whether an upstream project was allowed to use what it uses, whether a short passage is protected at all.
- C headers and constants made from them (the linker map shows no headers); programs that generated code.
- Code inside a C library: Debian's `copyright` file is taken as it is.
- Code that is linked but whose symbols were inlined: "absent" means no symbol is there.
- Patents, trademarks, export rules, and whether the texts meet the law of a given country.

## The register

`decision` of a hint or a manual entry: `covered` (its notice is there anyway), `included` (a text in `licenses/` is added), `absent`, `no-code`, `noted`, or `unresolved`. **Unknown means `unresolved`, never a guess.**
One is unresolved: Go's CRC-32 for amd64. Its constants are "lifted from the Linux kernel" (GPL-2.0); they can be computed and are printed in a paper by Intel. But the code around them also follows the kernel's closely, and nothing explains the licence. Evidence: [crc32-origin](audits/2026-12-30-crc32-origin.md); builds without that code: [crc32-alternatives](audits/2026-12-30-crc32-alternatives.md). It is a legal question.
Most Go programs contain them. (Go's SHA-512 for arm64 also names the kernel; there Go's history records the permission of the owner, Linaro.)

### After an update of Go, a module, Debian or `internal/bbr`

CI fails and names what changed. That is intended, also if only a version changed.

1. Download the evidence: `gh run download RUN -p 'build-*' -p 'nolibdeflate-*'`.
2. `scripts/licenses.py check EVIDENCE...` lists the differences; `scripts/licenses.py propose EVIDENCE...` prints all entries as they would be, with `reviewed: null`.
3. Read what is new, at its source. Take the entry over, fill in licence, decision, reason, and `reviewed` with name and date. Old reviews of unchanged entries stay.
4. Look at the manual entries too: does Go still use the same Unicode version, the same origins?

### Approval

`approval` is `null`, so nothing can be published. For a release the owner, and nobody for them, sets `{"by": ..., "date": ..., "register": ...}` with the hash `scripts/licenses.py gate` prints. Any later change to the register makes it void.

## What is given along because of the static C library

glibc is LGPL-2.1-or-later and linked statically. So users get its source (`glibc-source.tar`) and what they need to link the programs with a changed one: `fcns-source.tar.gz` (FCN-S and all modules, builds
without network) and `libdeflate-source.tar`. [RELINK.md](RELINK.md) has the steps, and CI does them for every change with a modified glibc. libgcc comes under the GCC Runtime Library Exception; its text is included, its source is not.
