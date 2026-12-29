# Changelog

## [0.2.16](https://github.com/anatolykoptev/oxred/compare/v0.2.15...v0.2.16) (2026-12-29)


### Fixed

* restore literal paths and verified links with one tree scan per variant ([#171](https://github.com/anatolykoptev/oxred/issues/171)) ([9d42e0f](https://github.com/anatolykoptev/oxred/commit/9d42e0f0ba68a84f778988d5ab4c65cb031b263f))


### Documentation

* add AGENTS.md for Codex, linked to CLAUDE.md ([#161](https://github.com/anatolykoptev/oxred/issues/161)) ([17b653f](https://github.com/anatolykoptev/oxred/commit/17b653ff11f32cd0fd050dee309b3b05eb226732))

## [0.2.15](https://github.com/anatolykoptev/oxred/compare/v0.2.14...v0.2.15) (2026-12-28)


### Performance

* match Go mutation timeouts to test scope and restore APFS cloning ([#168](https://github.com/anatolykoptev/oxred/issues/168)) ([d21c751](https://github.com/anatolykoptev/oxred/commit/d21c751d857ac579cae59fe69eb99d2d7ff1991a))

## [0.2.14](https://github.com/anatolykoptev/oxred/compare/v0.2.13...v0.2.14) (2026-12-26)


### Added

* report Go child coverage, per-test execution and equivalent mutation candidates ([#166](https://github.com/anatolykoptev/oxred/issues/166)) ([5d47f5d](https://github.com/anatolykoptev/oxred/commit/5d47f5dac9a100affd2894e410203a0a22cf8b3e))

## [0.2.13](https://github.com/anatolykoptev/oxred/compare/v0.2.12...v0.2.13) (2026-12-15)


### Added

* confirm adapted Go tests against merge-base dependencies ([#152](https://github.com/anatolykoptev/oxred/issues/152)) ([5c4eaa0](https://github.com/anatolykoptev/oxred/commit/5c4eaa0614849b53a62d2125ffac6d4f52731523))

## [0.2.12](https://github.com/anatolykoptev/oxred/compare/v0.2.11...v0.2.12) (2026-12-15)


### Fixed

* **queue:** give waiting projects first access to spare host slots ([#153](https://github.com/anatolykoptev/oxred/issues/153)) ([bed38a0](https://github.com/anatolykoptev/oxred/commit/bed38a021ea8838cc28612b557de3fffa429af30))

## [0.2.11](https://github.com/anatolykoptev/oxred/compare/v0.2.10...v0.2.11) (2026-12-15)


### Added

* run test commands through a repository wrapper pinned to the base commit ([#145](https://github.com/anatolykoptev/oxred/issues/145)) ([e1c9124](https://github.com/anatolykoptev/oxred/commit/e1c9124c31c37e16a55494f64394194bc4e0491b))

## [0.2.10](https://github.com/anatolykoptev/oxred/compare/v0.2.9...v0.2.10) (2026-12-15)


### Added

* **go:** resolve inconclusive reverts with confirmed line mutant kills ([#143](https://github.com/anatolykoptev/oxred/issues/143)) ([9d772ab](https://github.com/anatolykoptev/oxred/commit/9d772ab6a20bf9ffcb427e97398b74f140f5e494))

## [0.2.9](https://github.com/anatolykoptev/oxred/compare/v0.2.8...v0.2.9) (2026-12-15)


### Added

* **rust:** Rust adapter for mutation runs ([#121](https://github.com/anatolykoptev/oxred/issues/121)) ([33d7d32](https://github.com/anatolykoptev/oxred/commit/33d7d329d890f63a1b347f172c1334ee74a54292))

## [0.2.8](https://github.com/anatolykoptev/oxred/compare/v0.2.7...v0.2.8) (2026-12-15)


### Fixed

* **sandbox:** limit intermediate toolchain links to literal access ([#142](https://github.com/anatolykoptev/oxred/issues/142)) ([cedc061](https://github.com/anatolykoptev/oxred/commit/cedc061e21d9e30d3d2ab2c9b8ca64f0a88b4ae6))

## [0.2.7](https://github.com/anatolykoptev/oxred/compare/v0.2.6...v0.2.7) (2026-12-15)


### Added

* **action:** artifact-name input for the uploaded JSON report ([#101](https://github.com/anatolykoptev/oxred/issues/101)) ([c5d76a4](https://github.com/anatolykoptev/oxred/commit/c5d76a45997ee7b482066fcbac16d0aa3144d61c))
* **action:** pass the PR title to the policy stage ([#139](https://github.com/anatolykoptev/oxred/issues/139)) ([d707244](https://github.com/anatolykoptev/oxred/commit/d7072446630f6d021868c5d5405ffd71b5d602dd))


### Fixed

* **action:** json-path is a literal file path and may not be the --history file ([#110](https://github.com/anatolykoptev/oxred/issues/110)) ([02b826f](https://github.com/anatolykoptev/oxred/commit/02b826f9aba05ec78259b1e6c9d44be4cd70df63))
* **adapter:** strip the run dir from compiler detail only where a path starts ([#112](https://github.com/anatolykoptev/oxred/issues/112)) ([988f0ac](https://github.com/anatolykoptev/oxred/commit/988f0ac28c17128cc9603543a898e812a0a6150d))
* **cli:** an explicitly empty --title with --pr is a usage error ([#107](https://github.com/anatolykoptev/oxred/issues/107)) ([2c828af](https://github.com/anatolykoptev/oxred/commit/2c828afd3e003e464f366164084e47c8d57333a1))
* **cli:** refuse a --history path that is the held run slot file ([#114](https://github.com/anatolykoptev/oxred/issues/114)) ([fcaaf07](https://github.com/anatolykoptev/oxred/commit/fcaaf075bca53aa6328ac65cf0075aaa09fa14b5))
* **history:** record a history row when a run gives up on the host lock ([#108](https://github.com/anatolykoptev/oxred/issues/108)) ([2e1e842](https://github.com/anatolykoptev/oxred/commit/2e1e842eadf0daffa2e137cbe03cbb161adf4148))
* **identify:** judge helper ownership of a changed assertion by byte offset, not by git row ([#119](https://github.com/anatolykoptev/oxred/issues/119)) ([320b622](https://github.com/anatolykoptev/oxred/commit/320b622254fc74a68dae1f99617cd6cf469ad3a7))
* **identify:** mask Go string literals before judging a changed line as an assertion ([#109](https://github.com/anatolykoptev/oxred/issues/109)) ([71c600a](https://github.com/anatolykoptev/oxred/commit/71c600a9df08d0d8668828fa8ab4bbd24276664f))
* **linemutants:** count only base tests that build under the current GOOS/GOARCH ([#113](https://github.com/anatolykoptev/oxred/issues/113)) ([5fbc823](https://github.com/anatolykoptev/oxred/commit/5fbc82329d329314b78cdeaf36b2930c404eb4f7))
* **linemutants:** count survivors as not rechecked when the head baseline spends the pass budget ([#116](https://github.com/anatolykoptev/oxred/issues/116)) ([627c5ef](https://github.com/anatolykoptev/oxred/commit/627c5ef92df0b90fa457d64a708da64b56c30d1f))
* **linemutants:** match changed lines by physical position, not by //line directive ([#111](https://github.com/anatolykoptev/oxred/issues/111)) ([8f5e382](https://github.com/anatolykoptev/oxred/commit/8f5e3823c06f51b3b0b8ea04f0516ac781537599))
* **pr:** resolve the base of a --pr run to the tip of the base branch ([#120](https://github.com/anatolykoptev/oxred/issues/120)) ([1260f67](https://github.com/anatolykoptev/oxred/commit/1260f67361985bef2a5f0f0509bb188932fc5c6b))
* **recheck:** record an attempt for a replay that wrote no run ([#115](https://github.com/anatolykoptev/oxred/issues/115)) ([17a2b52](https://github.com/anatolykoptev/oxred/commit/17a2b5213633f8aba6c4e4611bd310a8a1b3c954))
* **report:** refuse a report whose object keys collide after sanitising ([#106](https://github.com/anatolykoptev/oxred/issues/106)) ([9a6cd20](https://github.com/anatolykoptev/oxred/commit/9a6cd2097578ae1ad137f76cbfe56561df3f3619))
* **sandbox:** restrict implicit loopback to complete listener snapshots ([#141](https://github.com/anatolykoptev/oxred/issues/141)) ([71b075d](https://github.com/anatolykoptev/oxred/commit/71b075df7e13d246c934c2c12235a7d3449e3290))
* **stats:** require --import-owner with --import instead of guessing it from the cwd origin ([#118](https://github.com/anatolykoptev/oxred/issues/118)) ([a3f99af](https://github.com/anatolykoptev/oxred/commit/a3f99af104c8491bb4e88f34a5b0711faa382ae4))
* **tsparse:** name a --link in the typescript hint only when the JS root can resolve through it ([#104](https://github.com/anatolykoptev/oxred/issues/104)) ([3e67132](https://github.com/anatolykoptev/oxred/commit/3e67132bdf8b6324ed52beda1fa0221ca2f8a861))
* **ts:** the missing-compiler-API case has its own parser exit status; the fallback no longer keys on stderr text ([#131](https://github.com/anatolykoptev/oxred/issues/131)) ([#134](https://github.com/anatolykoptev/oxred/issues/134)) ([8932d54](https://github.com/anatolykoptev/oxred/commit/8932d54be2efb3bf1a3cf74b7e72b5dafaadc11f))
* **vitest:** parse specs with a pinned TypeScript 6 when the repo has none with a JS API ([#130](https://github.com/anatolykoptev/oxred/issues/130)) ([d879340](https://github.com/anatolykoptev/oxred/commit/d87934077251fcffcf26ddfee04f7df97d1f7bc3))

## [0.2.6](https://github.com/anatolykoptev/oxred/compare/v0.2.5...v0.2.6) (2026-12-10)


### Added

* record why a run has no verdict; fix vitest env failures ([#89](https://github.com/anatolykoptev/oxred/issues/89)) ([195198c](https://github.com/anatolykoptev/oxred/commit/195198c7e1b97803f17e6cc71c2402f11ba11401))


### Fixed

* **identify:** judge changed assertions on comment-blanked code; stop early on unidentified ones ([#97](https://github.com/anatolykoptev/oxred/issues/97)) ([15cc5ce](https://github.com/anatolykoptev/oxred/commit/15cc5ce6e06c0e68178002b605570a51748d8f08))


### Documentation

* close README and safety-page drift after v0.2.5 ([#95](https://github.com/anatolykoptev/oxred/issues/95)) ([9a910b7](https://github.com/anatolykoptev/oxred/commit/9a910b7ed3afd6124d4937166cfb7008b69c4730))

## [0.2.5](https://github.com/anatolykoptev/oxred/compare/v0.2.4...v0.2.5) (2026-12-10)


### Fixed

* **report:** sanitise where it leaves the report ([#85](https://github.com/anatolykoptev/oxred/issues/85)) ([31aadfc](https://github.com/anatolykoptev/oxred/commit/31aadfcd2c85e6734a6e4f9593a1adc6ca39527d))

## [0.2.4](https://github.com/anatolykoptev/oxred/compare/v0.2.3...v0.2.4) (2026-12-10)


### Fixed

* **history:** refuse a --history path that aliases --json or the host lock ([#77](https://github.com/anatolykoptev/oxred/issues/77)) ([0c868dc](https://github.com/anatolykoptev/oxred/commit/0c868dcf8fd5ead5ba02c16dedeb47664f015f17))
* **lock:** FIFO-fair host lock with OXRED_SLOTS parallel runs ([#83](https://github.com/anatolykoptev/oxred/issues/83)) ([be43554](https://github.com/anatolykoptev/oxred/commit/be43554ba29b578ce97016518dfd6b6780e22c2a))
* **recheck:** record a state change when only the PR close time differs ([#69](https://github.com/anatolykoptev/oxred/issues/69)) ([86a20cc](https://github.com/anatolykoptev/oxred/commit/86a20cc7f28b1a69c9744566504d524f20327e9a))
* **vitest:** unlinked typescript is INCONCLUSIVE with a --link hint; reject --repo OWNER/NAME ([#80](https://github.com/anatolykoptev/oxred/issues/80)) ([f03f610](https://github.com/anatolykoptev/oxred/commit/f03f6101f7bc22dc7d2e8225c7dea91cf8e115a4))

## [0.2.3](https://github.com/anatolykoptev/oxred/compare/v0.2.2...v0.2.3) (2026-12-10)


### Added

* add a composite GitHub Action and a README comparison ([#67](https://github.com/anatolykoptev/oxred/issues/67)) ([5cddd68](https://github.com/anatolykoptev/oxred/commit/5cddd680eb55ba15807fb2492d7ec87fe54d6c48))
* check repo-declared paired-change rules from .oxred/policy.toml ([#64](https://github.com/anatolykoptev/oxred/issues/64)) ([ca6936c](https://github.com/anatolykoptev/oxred/commit/ca6936c338b3875155483779248c764de79034ba))

## [0.2.2](https://github.com/anatolykoptev/oxred/compare/v0.2.1...v0.2.2) (2026-12-09)


### Added

* re-check flagged PRs and report what happened to each finding ([#57](https://github.com/anatolykoptev/oxred/issues/57)) ([ddd9552](https://github.com/anatolykoptev/oxred/commit/ddd955202e3acdc49e7bba7886bc89b0ee22406c))

## [0.2.1](https://github.com/anatolykoptev/oxred/compare/v0.2.0...v0.2.1) (2026-12-09)


### Fixed

* **execute:** stub a new Go file's functions before calling the fine-revert pass NOT_RED ([#48](https://github.com/anatolykoptev/oxred/issues/48)) ([72a9729](https://github.com/anatolykoptev/oxred/commit/72a97298919928960dbb05db59ac8c1441c999a7))
* **vitest:** packages and package tsconfig targets missing from the clone are INCONCLUSIVE ([#49](https://github.com/anatolykoptev/oxred/issues/49)) ([273b30d](https://github.com/anatolykoptev/oxred/commit/273b30d80d6ae44b85e8b8682de8e7646a1cd44c))


### Documentation

* **verdicts:** state the UNSUPPORTED and NO_PROD_CHANGE exception by selected adapters ([#55](https://github.com/anatolykoptev/oxred/issues/55)) ([5b1f030](https://github.com/anatolykoptev/oxred/commit/5b1f030b6c50dd6f56e3efe9ff4461adba9421dc)), closes [#44](https://github.com/anatolykoptev/oxred/issues/44)

## [0.2.0](https://github.com/anatolykoptev/oxred/compare/v0.1.2...v0.2.0) (2026-12-09)


### Added

* keep a run history and report how often oxred flags a problem ([#50](https://github.com/anatolykoptev/oxred/issues/50)) ([7c68da9](https://github.com/anatolykoptev/oxred/commit/7c68da97baa237bfd167ad74408b317e20c6b703))
* line-level mutants for the changed Go lines, ported from go-mutants, reported as surviving_mutant findings ([#16](https://github.com/anatolykoptev/oxred/issues/16)) ([821efda](https://github.com/anatolykoptev/oxred/commit/821efda974dace35da8df5d3b6efd6ed085353e5))
* recheck surviving line mutants against the whole test package ([#31](https://github.com/anatolykoptev/oxred/issues/31)) ([076620c](https://github.com/anatolykoptev/oxred/commit/076620c5f4d71b99cafcf6cb74e4f05ab6dc75b7))


### Fixed

* **classify:** Rust *_tests.rs and tests.rs are test files; a Rust-test-only diff is NO_PROD_CHANGE ([#36](https://github.com/anatolykoptev/oxred/issues/36)) ([964757f](https://github.com/anatolykoptev/oxred/commit/964757ff5ed3721f86413da353b78e9e8132ff93))
* **linemutants:** keep the unit in duplicate-test notes; correct two doc claims ([#42](https://github.com/anatolykoptev/oxred/issues/42)) ([d9c14a4](https://github.com/anatolykoptev/oxred/commit/d9c14a4d4986f73d552ce6eef8e5e439a7d0bd63))
* **pytest:** keep a missing project module HEAD_FAILS, not INCONCLUSIVE ([#17](https://github.com/anatolykoptev/oxred/issues/17)) ([cc07e0a](https://github.com/anatolykoptev/oxred/commit/cc07e0a0ddcb9479b7fc7b1087bb1f1ea7fa3588))
* **report:** a repeated error in the human report names its source ([#51](https://github.com/anatolykoptev/oxred/issues/51)) ([6fc57ba](https://github.com/anatolykoptev/oxred/commit/6fc57ba27ded1fa7a7af758e49d06a8823c103f0))
* **report:** keep the label of a base variant whose error repeats an earlier one ([#45](https://github.com/anatolykoptev/oxred/issues/45)) ([d7f8cd9](https://github.com/anatolykoptev/oxred/commit/d7f8cd9e4c3182534e5abd0b5c44e394a47c2b38))
* **report:** label head and base errors in the human report ([#40](https://github.com/anatolykoptev/oxred/issues/40)) ([77eb067](https://github.com/anatolykoptev/oxred/commit/77eb067e5f0f81bb14d3e3bf140b84d3295859dc))


### Documentation

* **verdicts:** state the Rust test-file name rule and the unsupported test-only verdict ([#43](https://github.com/anatolykoptev/oxred/issues/43)) ([25b40ba](https://github.com/anatolykoptev/oxred/commit/25b40ba5983ce0459bb593de4a728bda547a4ecd))

## [0.1.2](https://github.com/anatolykoptev/oxred/compare/v0.1.1...v0.1.2) (2026-12-07)


### Fixed

* **pytest:** use the repo's .venv and report a missing import as INCONCLUSIVE ([#8](https://github.com/anatolykoptev/oxred/issues/8)) ([#12](https://github.com/anatolykoptev/oxred/issues/12)) ([82e5120](https://github.com/anatolykoptev/oxred/commit/82e5120297cff30f18749852a5c557324f155dd5))

## [0.1.1](https://github.com/anatolykoptev/oxred/compare/v0.1.0...v0.1.1) (2026-12-07)


### Added

* report changed production lines that no diff-derived test executes ([#7](https://github.com/anatolykoptev/oxred/issues/7)) ([945b1d8](https://github.com/anatolykoptev/oxred/commit/945b1d819e9a82c0e66d0ca858cd81048d52c746))


### Fixed

* make Go build failures actionable ([#4](https://github.com/anatolykoptev/oxred/issues/4)) ([52bc132](https://github.com/anatolykoptev/oxred/commit/52bc132fac9f3b4e5569e471f1faffeda2c750bb))
* **release:** drop the release-as pin so the next release is 0.1.1 ([#10](https://github.com/anatolykoptev/oxred/issues/10)) ([67f2188](https://github.com/anatolykoptev/oxred/commit/67f21889b529493029177498a9106ea860d3b66c))

## 0.1.0 (2026-12-07)


### Documentation

* prepare oxred for public use ([f98f5d4](https://github.com/anatolykoptev/oxred/commit/f98f5d4ad14e86fdafe84018586ee916bc4cb32d))

## [Unreleased]

No changes yet.
