# Portal fonts

The portal serves these fonts itself, from the binary. A gateway host often has no internet access, so the portal
never loads a font from another site. `../fonts.css` has the `@font-face` rules. docs/portal.md, section 9, tells how
the pages use them.

| File | Font | Version | Source | Licence |
|---|---|---|---|---|
| `inter.woff2` | Inter, variable | 4.1 | `Inter-4.1.zip` of the rsms/inter release v4.1, file `InterVariable.ttf` | SIL Open Font License 1.1, `inter-OFL.txt` |
| `jetbrains-mono.woff2` | JetBrains Mono, variable | 2.304 | `JetBrainsMono-2.304.zip` of the JetBrains/JetBrainsMono release v2.304, file `fonts/variable/JetBrainsMono[wght].ttf` | SIL Open Font License 1.1, `jetbrains-mono-OFL.txt` |

SHA-256 of the release files:

| File | SHA-256 |
|---|---|
| `Inter-4.1.zip` | `9883fdd4a49d4fb66bd8177ba6625ef9a64aa45899767dde3d36aa425756b11e` |
| `JetBrainsMono-2.304.zip` | `6f6376c6ed2960ea8a963cd7387ec9d76e3f629125bc33d1fdcd7eb7012f7bbf` |

## How the files were made

Each file is a subset of the release font, made with fonttools 4.69.1 and its brotli module. The subset keeps:

- The weight axis from 400 to 700. The pages use 400, 500, 600 and 700. Inter keeps its optical size axis.
- Latin, Latin-1, Latin Extended A, B and Additional, the IPA and spacing marks, and the combining marks.
- Greek, Greek Extended, Cyrillic and Cyrillic Supplement.
- Punctuation, currency, letter-like symbols, arrows, maths operators, technical symbols, enclosed numbers, box
  drawing, geometric shapes, misc symbols and dingbats, as far as each font has them.
- All OpenType layout features.

Other scripts, such as Arabic, Hebrew or Chinese, are not in the subset. Text in them shows in a font of the system.

```sh
U="U+0000-024F,U+0259,U+02B0-036F,U+0370-03FF,U+0400-052F,U+1E00-1EFF,U+1F00-1FFF,U+2000-206F,U+20A0-20C0,U+2100-214F,U+2190-21FF,U+2200-22FF,U+2300-23FF,U+2460-24FF,U+2500-25FF,U+2600-26FF,U+2700-27BF,U+2C60-2C7F,U+A720-A7FF,U+FEFF,U+FFFD"
fonttools varLib.instancer InterVariable.ttf wght=400:700 -o inter.ttf
pyftsubset inter.ttf --unicodes="$U" --layout-features='*' --flavor=woff2 --output-file=inter.woff2
fonttools varLib.instancer 'JetBrainsMono[wght].ttf' wght=400:700 -o jetbrains-mono.ttf
pyftsubset jetbrains-mono.ttf --unicodes="$U" --layout-features='*' --flavor=woff2 --output-file=jetbrains-mono.woff2
```

## Marks that neither font has

Neither font has ✔, ✖, ⏸, ◐ and ☰. The pages draw these as icons of `../icons.svg`. JetBrains Mono is the
font of all text. Inter is its fallback in `../portal.css`, so a mark that only Inter has still shows in a portal font.

When a page gets a new mark, check that one of the two fonts has it. If none has it, add a symbol to `../icons.svg`
and the mark to `glyphIcons` in `internal/portal/icons.go`. `ci/e2e/tests/fonts.spec.ts` fails on a page that shows a
glyph in another font.
