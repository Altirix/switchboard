# Portal fonts

The portal serves its font itself, from the binary. A gateway host often has no internet access, so the portal
never loads a font from another site. `../fonts.css` has the `@font-face` rules. docs/portal.md, section 9, tells how
the pages use them.

| File | Font | Source | Licence |
|---|---|---|---|
| `pragmasevka-regular.woff2` | Pragmasevka, weight 400 | `package/fonts/pragmasevka-regular.woff2` of the npm package `@aptre/pragmasevka` 1.0.5 | SIL Open Font License 1.1, `pragmasevka-OFL.txt` |
| `pragmasevka-bold.woff2` | Pragmasevka, weight 700 | `package/fonts/pragmasevka-bold.woff2` of the same package | The same |

Pragmasevka is a build of Iosevka, made by shytikov/pragmasevka. The npm package is its web font.

SHA-256 of the package file:

| File | SHA-256 |
|---|---|
| `pragmasevka-1.0.5.tgz` | `e78cf3575e7dcd00f9e5d74cf63f507e79ea117dc203043a3f6953eb4c218e9b` |

## How the files were made

Each file is a subset of the font in the package, made with fonttools 4.69.1 and its brotli module. The subset keeps:

- Latin, Latin-1, Latin Extended A, B and Additional, the IPA and spacing marks, and the combining marks.
- Greek, Greek Extended, Cyrillic and Cyrillic Supplement.
- Punctuation, currency, letter-like symbols, arrows, maths operators, technical symbols, enclosed numbers, box
  drawing, geometric shapes, misc symbols and dingbats, as far as the font has them.
- The OpenType layout features that fonttools keeps by default.

Other scripts, such as Arabic, Hebrew or Chinese, are not in the subset. Text in them shows in a font of the system.

```sh
U="U+0000-024F,U+0259,U+02B0-036F,U+0370-03FF,U+0400-052F,U+1E00-1EFF,U+1F00-1FFF,U+2000-206F,U+20A0-20C0,U+2100-214F,U+2190-21FF,U+2200-22FF,U+2300-23FF,U+2460-24FF,U+2500-25FF,U+2600-26FF,U+2700-27BF,U+2C60-2C7F,U+A720-A7FF,U+FEFF,U+FFFD"
for w in regular bold; do
  pyftsubset "package/fonts/pragmasevka-$w.woff2" --unicodes="$U" --flavor=woff2 --output-file="pragmasevka-$w.woff2"
done
```

## Marks that are icons

The pages draw ✔, ✖, ⚠, ⏸, ◐ and ☰ as icons of `../icons.svg`, so that they stay clear at a small size. `glyphIcons` in
`internal/portal/icons.go` lists them.

When a page gets a new mark, check that the font has it. If it does not, add a symbol to `../icons.svg` and the mark
to `glyphIcons`. `ci/e2e/tests/fonts.spec.ts` fails on a page that shows a glyph in another font.
