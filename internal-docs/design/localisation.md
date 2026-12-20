# Localisation

This page covers what it takes for Canary to speak a second language. The
documentation site and the landing page already ship in Traditional Chinese
and in Simplified Chinese generated from it. The product itself (the CLI, the
app, a `display.language` setting) is not translated, and none of that design
is built.

## Built: documentation translations

- English is the master.
- A translation records the git blob id of the English source it was
  translated from. A translation that
  is behind renders with a notice, and `make docs-translations-check` lists
  it. It does not fail `make check`.
- Traditional Chinese in Hong Kong usage is the authored language (止蝕, 孖展,
  風險敞口).
- Simplified is generated from it at build (`tools/docs-html/simplified.go`).
  This works because Traditional to Simplified is almost one-to-one, and the
  reverse is not.
- A tracked file under `docs/docs/zh-hans/` fails the build.
- The landing page is translated by string pairs in `landing-zh-hant.txt`.
- Each translated page says that a model translated it and that no native
  speaker has reviewed it.

## Owner decisions

1. Traditional Chinese in Hong Kong usage is the authored master. Simplified
   is generated from it and ships with it.
2. `display.language` is the one source of the language for the app and the
   CLI. Before the daemon answers, they use English.
3. MCP stays English end to end.
4. The choice of the width padder's dependency (`golang.org/x/text/width`,
   `go-runewidth` or a hand-kept table) waits until the product is
   translated. The width padder lines up terminal columns by display width
   (see below).
5. A translation that is behind its English source does not fail
   `make check`.
6. Pages are published before a native speaker has read them: getting them
   out sooner comes before quality. Specialised proofreads follow once the
   pages are online.

## Design for the product, not built

- There is one setting, `display.language`. It is in the `owner` class of
  [platform settings](platform-settings.md), with the values `en` and
  `zh-Hant`, and later `zh-Hans`. There is no environment
  variable and no `config.toml` key: `LANG` is the machine's locale, not the
  owner's choice for this desk.
- Strings go in a plain JSON catalogue keyed by the English string
  (`internal/i18n`). A missing or unused key fails a gate. The catalogue does
  not use `golang.org/x/text/message`, because a locale formatter would change
  money and date figures that the golden tests pin.
- A width-aware padder lands before the first translated label, because a
  Chinese label takes two terminal cells per rune.
- Golden render tests (which compare output with a stored expected copy)
  run per language. The English goldens stay byte-identical.
- Some things stay English: identifiers the reader types (commands, flags,
  keys, JSON fields, enum values, paths), log lines, the daemon's error text,
  the MCP server, and output printed before the daemon answers. `canary --help`
  summaries are translated; usage lines are not.

## Cultural choices

Proofreaders may overrule these.

- The name stays `Canary`, in Latin letters. 金絲雀 carries a pejorative slang
  sense, so a Chinese name needs a naming review by a native speaker first.
- Red is not a page accent. In Canary it means warning or loss, and markets
  disagree on price colours. Whether the app's gain and loss colours follow
  the reader is decided when the app is translated.
- No figure in the product or the docs is altered for luck.

Still open:

- a native speaker's read of the pages;
- a native read of the mainland-leaning choices in the Simplified glossary
  (开盘, 财报, 做市商);
- a native reader's confirmation of the price colours used in Hong Kong.
