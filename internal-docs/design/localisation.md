# Localisation

What it takes for Canary to speak a second language, and the decisions already
taken. Read before translating any product surface. State (2026-11-05): the
documentation site and landing page ship Traditional and generated Simplified
Chinese. The product itself (CLI, app, a `display.language` setting) is not
translated and none of that design is built.

## Built: documentation translations

- English is the master. A translation records the git blob of its English
  source; one that is behind renders with a notice and is listed by
  `make docs-translations-check`. It does not fail `make check`.
- Traditional Chinese in Hong Kong usage is authored (止蝕, 孖展, 風險敞口).
  Simplified is generated from it at build
  (`scripts/docgen/docs-html/simplified.go`), because Traditional to
  Simplified is almost one-to-one and the reverse is not. A tracked file
  under `docs/docs/zh-hans/` fails the build.
- The landing page is translated by string pairs in `landing-zh-hant.txt`.
- Each translated page says a model translated it and no native speaker has
  reviewed it.

## Owner decisions

1. 2026-11-04 12:34 CET: Traditional Chinese in Hong Kong usage is the
   authored master; Simplified is generated from it and ships with it.
2. 2026-11-05 08:10 CET: `display.language` is the one source for the app and
   the CLI, with English before the daemon answers.
3. 2026-11-05 08:10 CET: MCP stays English end to end.
4. 2026-11-05 08:10 CET: the width padder's dependency
   (`golang.org/x/text/width`, `go-runewidth` or a hand-kept table) waits
   until the product is translated.
5. 2026-11-05 08:10 CET: a translation behind its English source does not fail
   `make check`.
6. 2026-11-05 08:10 CET: publish without a native read, time over quality,
   with specialised proofreads once the pages are online.

## Design for the product, not built

- One setting, `display.language` (owner class; `en`, `zh-Hant`, later
  `zh-Hans`). No environment variable and no `config.toml` key: `LANG` is the
  machine's locale, not the owner's choice for this desk.
- A plain JSON catalogue keyed by the English string (`internal/i18n`). A
  missing or unused key fails a gate. Not `golang.org/x/text/message`: a
  locale formatter would change money and date figures that the golden tests
  pin.
- A width-aware padder lands before the first translated label: a Chinese
  label is two terminal cells per rune.
- Golden render tests run per language; the English goldens stay
  byte-identical.
- Stays English: identifiers the reader types (commands, flags, keys, JSON
  fields, enum values, paths), log lines, the daemon's error text, the MCP
  server, and output printed before the daemon answers. `canary --help`
  summaries are translated; usage lines are not.

## Cultural choices

Reviewed 2026-11-05 08:43 CET at the owner's request; proofreaders may
overrule.

- The name stays `Canary` in Latin letters. 金絲雀 carries a pejorative slang
  sense, so a Chinese name needs a native naming review first.
- Red is not a page accent: it means warning or loss in Canary, and markets
  disagree on price colours. Whether the app's gain and loss colours follow
  the reader is decided when the app is translated.
- No figure in the product or docs is altered for luck.

Open: a native read of the pages and of the Simplified glossary's
mainland-leaning choices (开盘, 财报, 做市商), and a native reader's
confirmation of Hong Kong's price colours.
