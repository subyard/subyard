# keyanswer

`Answer(input string) (yes, no, ok bool)` recognizes English `yes` and `no`
without regard to case. It also recognizes the unshifted and shifted characters
at the US Y and N key positions in the supported layouts.

| Layout | Y position | N position |
|---|---|---|
| US QWERTY and French AZERTY | `y`, `Y` | `n`, `N` |
| German QWERTZ | `z`, `Z` | `n`, `N` |
| Russian, Ukrainian and Belarusian ЙЦУКЕН | `н`, `Н` | `т`, `Т` |
| Greek | `υ`, `Υ` | `ν`, `Ν` |
| Hebrew (standard XKB) | `ט`, `Y` | `מ`, `N` |

Ambiguity is checked across this table. A character in both columns is rejected.
Bulgarian traditional phonetic is outside the supported set. Its N position
produces `н`, which is accepted as yes within the supported set. The module
uses the input characters alone and trims surrounding whitespace. Empty and
unrecognized answers return `ok == false`. Callers choose their own default.

The positions correspond to `AD06` and `AB06` in the
[XKB symbols definitions](https://xkeyboard-config.freedesktop.org/doc/symbols/).
