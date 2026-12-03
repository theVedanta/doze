package setup

import (
	"io"
	"strings"

	"rsc.io/qr"
)

// QR writes text as a QR code made of half-block characters (two modules per character
// row), dark on the terminal's light-on-dark default, with a quiet zone. Returns false
// when the text cannot be encoded.
func QR(w io.Writer, text string) bool {
	c, err := qr.Encode(text, qr.L)
	if err != nil {
		return false
	}
	_, _ = io.WriteString(w, qrString(c.Size, c.Black))
	return true
}

func qrString(size int, black func(x, y int) bool) string {
	const quiet = 2
	dark := func(x, y int) bool {
		if x < 0 || y < 0 || x >= size || y >= size {
			return false
		}
		return black(x, y)
	}
	var b strings.Builder
	for y := -quiet; y < size+quiet; y += 2 {
		b.WriteString("  ")
		for x := -quiet; x < size+quiet; x++ {
			// light modules are drawn (█), dark ones left blank, so the code reads on dark terminals
			top, bot := !dark(x, y), !dark(x, y+1)
			switch {
			case top && bot:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bot:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}
