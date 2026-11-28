package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"strings"
)

// Factory web visual design tokens matching web/app/public/board.css.
var (
	colCanvas    = color.RGBA{R: 238, G: 243, B: 246, A: 255} // #eef3f6
	colSurface   = color.RGBA{R: 255, G: 255, B: 255, A: 255} // #ffffff
	colColumn    = color.RGBA{R: 226, G: 234, B: 240, A: 255} // #e2eaf0
	colLine      = color.RGBA{R: 200, G: 213, B: 222, A: 255} // #c8d5de
	colInk       = color.RGBA{R: 38, G: 59, B: 77, A: 255}    // #263b4d
	colMuted     = color.RGBA{R: 82, G: 107, B: 125, A: 255}  // #526b7d
	colTeal      = color.RGBA{R: 23, G: 111, B: 115, A: 255}  // #176f73
	colAmberBg   = color.RGBA{R: 255, G: 243, B: 216, A: 255} // #fff3d8
	colAmberLine = color.RGBA{R: 186, G: 133, B: 44, A: 255}  // #ba852c
	colAmberInk  = color.RGBA{R: 118, G: 80, B: 11, A: 255}   // #76500b
	colGapBg     = color.RGBA{R: 255, G: 241, B: 238, A: 255} // #fff1ee
	colGapLine   = color.RGBA{R: 231, G: 196, B: 187, A: 255} // #e7c4bb
	colGapInk    = color.RGBA{R: 137, G: 56, B: 35, A: 255}   // #893823
	colTermBg    = color.RGBA{R: 13, G: 17, B: 23, A: 255}    // #0d1117
)

func fillRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	r := image.Rect(x, y, x+w, y+h).Intersect(img.Bounds())
	draw.Draw(img, r, &image.Uniform{C: c}, image.Point{}, draw.Src)
}

func strokeRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	fillRect(img, x, y, w, 1, c)
	fillRect(img, x, y+h-1, w, 1, c)
	fillRect(img, x, y, 1, h, c)
	fillRect(img, x+w-1, y, 1, h, c)
}

func badgeColors(badge string) (color.RGBA, color.RGBA) {
	upper := strings.ToUpper(badge)
	switch {
	case strings.Contains(upper, "GAP") || strings.Contains(upper, "FAIL"):
		return colGapBg, colGapInk
	case strings.Contains(upper, "PAUSE") || strings.Contains(upper, "STALE"):
		return colAmberBg, colAmberInk
	default:
		return colTeal, colSurface
	}
}

func drawPill(img *image.RGBA, x, y int, text string, bg, fg color.RGBA) int {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return x
	}
	scale := 2
	w := len(clean)*6*scale + 20
	h := 7*scale + 12
	fillRect(img, x, y, w, h, bg)
	drawScaledText(img, x+10, y+6, scale, clean, fg)
	return x + w + 12
}

func drawHeaderBar(img *image.RGBA, badge, title, rightLabel string) {
	w := img.Bounds().Dx()
	fillRect(img, 0, 0, w, 52, colSurface)
	fillRect(img, 0, 0, w, 4, colTeal)
	fillRect(img, 0, 51, w, 1, colLine)
	nextX := drawPill(img, 24, 14, "FACTORY", colColumn, colInk)
	pillBg, pillFg := badgeColors(badge)
	nextX = drawPill(img, nextX, 14, badge, pillBg, pillFg)
	maxTitleChars := (w - nextX - 200) / 12
	if maxTitleChars < 12 {
		maxTitleChars = 12
	}
	trimmedTitle := clampText(title, maxTitleChars)
	drawScaledText(img, nextX+4, 19, 2, trimmedTitle, colInk)
	if rightLabel != "" {
		rx := w - 24 - len(rightLabel)*12
		if rx > nextX+len(trimmedTitle)*12+16 {
			drawScaledText(img, rx, 19, 2, rightLabel, colMuted)
		}
	}
}

func drawFooterCaption(img *image.RGBA, caption, roleHandoff string) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	top := h - 78
	fillRect(img, 0, top, w, 78, colSurface)
	fillRect(img, 0, top, w, 1, colLine)
	if roleHandoff != "" {
		fillRect(img, 24, top+10, 4, 20, colAmberLine)
		drawScaledText(img, 36, top+13, 2, clampText(roleHandoff, 95), colAmberInk)
	}
	lines := wrapText(caption, (w-64)/12)
	for i := 0; i < len(lines) && i < 2; i++ {
		drawScaledText(img, 24, top+36+i*18, 2, lines[i], colInk)
	}
}

func clampText(s string, maxChars int) string {
	if len(s) <= maxChars || maxChars <= 3 {
		return s
	}
	return s[:maxChars-3] + "..."
}

func renderChapterCard(w, h int, ch editorialChapter) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fillRect(img, 0, 0, w, h, colCanvas)
	cx, cy, cw, chBox := 96, 84, w-192, h-168
	fillRect(img, cx, cy, cw, chBox, colSurface)
	strokeRect(img, cx, cy, cw, chBox, colLine)
	accent := colTeal
	if strings.Contains(strings.ToUpper(ch.Badge), "GAP") {
		accent = colGapInk
	}
	fillRect(img, cx, cy, cw, 6, accent)

	pillBg, pillFg := badgeColors(ch.Badge)
	drawScaledText(img, cx+48, cy+38, 2, "FACTORY / OPERATING WALKTHROUGH", colMuted)
	if ch.Badge != "" {
		drawPill(img, cx+cw-48-(len(ch.Badge)*12+20), cy+30, ch.Badge, pillBg, pillFg)
	}
	y := cy + 78
	for _, line := range wrapText(ch.Title, (cw-96)/(6*3)) {
		drawScaledText(img, cx+48, y, 3, line, colInk)
		y += 32
	}
	y += 8
	if ch.RoleHandoff != "" {
		fillRect(img, cx+48, y, cw-96, 38, colAmberBg)
		fillRect(img, cx+48, y, 5, 38, colAmberLine)
		drawScaledText(img, cx+66, y+12, 2, clampText("HANDOFF: "+ch.RoleHandoff, 78), colAmberInk)
		y += 54
	}
	drawCardBody(img, cx+48, y, cw-96, ch.Caption, ch.Bullets)
	return img
}

func drawCardBody(img *image.RGBA, x, y, maxW int, caption string, bullets []string) {
	maxCols := maxW / 12
	for _, line := range wrapText(caption, maxCols) {
		drawScaledText(img, x, y, 2, line, colMuted)
		y += 22
	}
	y += 14
	for i, bullet := range bullets {
		if i >= 6 {
			break
		}
		boxBg, boxInk := colColumn, colInk
		if strings.HasPrefix(strings.ToUpper(bullet), "GAP") || strings.HasPrefix(strings.ToUpper(bullet), "MISSING") {
			boxBg, boxInk = colGapBg, colGapInk
		}
		fillRect(img, x, y, maxW, 30, boxBg)
		strokeRect(img, x, y, maxW, 30, colLine)
		drawScaledText(img, x+12, y+8, 2, clampText("- "+bullet, maxCols-3), boxInk)
		y += 38
	}
}

func composeDesktopFrame(src image.Image, w, h int, ch editorialChapter, label string) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fillRect(img, 0, 0, w, h, colCanvas)
	drawHeaderBar(img, ch.Badge, ch.Title, label)
	drawFooterCaption(img, ch.Caption, ch.RoleHandoff)
	areaX, areaY, areaW, areaH := 24, 62, w-48, h-150
	scaled := scaleToFit(src, areaW-4, areaH-4)
	sb := scaled.Bounds()
	px := areaX + (areaW-sb.Dx())/2
	py := areaY + (areaH-sb.Dy())/2
	strokeRect(img, px-2, py-2, sb.Dx()+4, sb.Dy()+4, colLine)
	draw.Draw(img, image.Rect(px, py, px+sb.Dx(), py+sb.Dy()), scaled, sb.Min, draw.Src)
	return img
}

func composePhoneFrame(src image.Image, w, h int, ch editorialChapter, label string) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fillRect(img, 0, 0, w, h, colCanvas)
	drawHeaderBar(img, ch.Badge, ch.Title, label)
	drawFooterCaption(img, ch.Caption, ch.RoleHandoff)
	scaled := scaleToFit(src, 280, h-174)
	sb := scaled.Bounds()
	px := 110
	py := 64 + (h-152-sb.Dy())/2
	fillRect(img, px-10, py-14, sb.Dx()+20, sb.Dy()+28, colInk)
	draw.Draw(img, image.Rect(px, py, px+sb.Dx(), py+sb.Dy()), scaled, sb.Min, draw.Src)

	cardX, cardY, cardW := px+sb.Dx()+44, 90, w-(px+sb.Dx()+88)
	fillRect(img, cardX, cardY, cardW, h-200, colSurface)
	strokeRect(img, cardX, cardY, cardW, h-200, colLine)
	fillRect(img, cardX, cardY, cardW, 5, colTeal)
	drawScaledText(img, cardX+28, cardY+26, 2, "RESPONSIVE PHONE LAYOUT (390x844)", colMuted)
	y := cardY + 58
	for _, line := range wrapText(ch.Title, (cardW-56)/12) {
		drawScaledText(img, cardX+28, y, 2, line, colInk)
		y += 22
	}
	drawCardBody(img, cardX+28, y+12, cardW-56, ch.Caption, ch.Bullets)
	return img
}

func scaleToFit(src image.Image, maxW, maxH int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 1, 1))
	}
	scale := math.Min(float64(maxW)/float64(sw), float64(maxH)/float64(sh))
	if scale > 1.0 {
		scale = 1.0
	}
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	rgbaSrc, ok := src.(*image.RGBA)
	if !ok {
		rgbaSrc = image.NewRGBA(b)
		draw.Draw(rgbaSrc, b, src, b.Min, draw.Src)
	}
	copyNearestRGBA(rgbaSrc, dst)
	return dst
}

func copyNearestRGBA(src, dst *image.RGBA) {
	sb, db := src.Bounds(), dst.Bounds()
	sw, sh, dw, dh := sb.Dx(), sb.Dy(), db.Dx(), db.Dy()
	for y := 0; y < dh; y++ {
		sy := sb.Min.Y + y*sh/dh
		for x := 0; x < dw; x++ {
			sx := sb.Min.X + x*sw/dw
			offS := (sy-sb.Min.Y)*src.Stride + (sx-sb.Min.X)*4
			offD := y*dst.Stride + x*4
			copy(dst.Pix[offD:offD+4], src.Pix[offS:offS+4])
		}
	}
}

func decodePNGImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return img, nil
}

func encodeJPEGBytes(img *image.RGBA) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeRGBAGIF(outPath string, frames []*image.RGBA, delayCS, minFrames int) (GIFStats, error) {
	if len(frames) < minFrames {
		return GIFStats{}, fmt.Errorf("chapter gif %s: %d frames < %d", outPath, len(frames), minFrames)
	}
	const chapterMaxGIFFrames = 45
	indices, scaledDelay := sampleIndices(len(frames), chapterMaxGIFFrames, delayCS)
	anim := &gif.GIF{LoopCount: 0}
	var prevSrc *image.RGBA
	var prevPal *image.Paletted
	for _, idx := range indices {
		src := frames[idx]
		if src != prevSrc || prevPal == nil {
			scaled := scaleToFit(src, 640, 360)
			dst := image.NewPaletted(scaled.Bounds(), palette.Plan9)
			quantizeRGBA(scaled, dst, &plan9LUT)
			prevSrc, prevPal = src, dst
		}
		anim.Image = append(anim.Image, prevPal)
		anim.Delay = append(anim.Delay, scaledDelay)
		anim.Disposal = append(anim.Disposal, gif.DisposalNone)
	}
	if err := writeGIFAtomic(outPath, anim); err != nil {
		return GIFStats{}, err
	}
	return VerifyGIF(outPath, minFrames)
}

func sampleIndices(n, limit, delayCS int) ([]int, int) {
	if n <= limit {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out, delayCS
	}
	out := make([]int, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, i*(n-1)/(limit-1))
	}
	scaled := int(math.Round(float64(delayCS) * float64(n) / float64(limit)))
	if scaled < 2 {
		scaled = 2
	}
	return out, scaled
}
