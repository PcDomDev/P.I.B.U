package core

import (
	"fmt"
	"strings"

	qrcode "github.com/skip2/go-qrcode"
)

// QRSVG renders text as an SVG QR code (dark modules on a white rounded card).
func QRSVG(text string) string {
	q, err := qrcode.New(text, qrcode.Medium)
	if err != nil {
		return ""
	}
	q.DisableBorder = true
	bm := q.Bitmap()
	n := len(bm)
	var b strings.Builder
	pad := 3
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><rect width="100%%" height="100%%" rx="3" fill="#fff"/><path fill="#111" d="`, n+2*pad, n+2*pad)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if bm[y][x] {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+pad, y+pad)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}
