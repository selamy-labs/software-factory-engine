// Command media measures FFmpeg-decoded video brightness, encodes/verifies
// animated GIFs, and renders asciinema v2 casts to MJPEG frames.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	defaultBrightThreshold = 160
	defaultMinFrames       = 20
	defaultMinBrightRatio  = 0.0050
	maxGIFFrames           = 120
)

// BrightStats holds pixel luma measurements across every decoded frame.
type BrightStats struct {
	Frames           int     `json:"frames"`
	BrightPixels     int64   `json:"bright_pixels"`
	TotalPixels      int64   `json:"total_pixels"`
	BrightRatio      float64 `json:"bright_ratio"`
	BrightRatioFixed string  `json:"bright_ratio_fixed"`
}

// GIFStats reports verified GIF frame geometry after encode or decode.
type GIFStats struct {
	Frames int `json:"frames"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: media <bright-ratio|frames-to-gif|verify-gif|render-cast|compose-editorial> ...")
		return 2
	}
	var err error
	switch args[0] {
	case "bright-ratio":
		err = cmdBrightRatio(args[1:], stdout, stderr)
	case "frames-to-gif":
		err = cmdFramesToGIF(args[1:], stdout, stderr)
	case "verify-gif":
		err = cmdVerifyGIF(args[1:], stdout, stderr)
	case "render-cast":
		err = cmdRenderCast(args[1:], stdout, stderr)
	case "compose-editorial":
		err = cmdComposeEditorial(args[1:], stdout, stderr)
	default:
		err = fmt.Errorf("unknown subcommand %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func cmdBrightRatio(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bright-ratio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	minFrames := fs.Int("min-frames", defaultMinFrames, "minimum required frame count")
	minRatio := fs.Float64("min-ratio", defaultMinBrightRatio, "minimum required bright ratio")
	threshold := fs.Int("threshold", defaultBrightThreshold, "8-bit luma threshold")
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := collectImagePaths(fs.Args())
	if err != nil {
		return err
	}
	stats, err := MeasureBrightRatio(paths, uint8(*threshold), *minFrames, *minRatio)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(stats)
}

func cmdFramesToGIF(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("frames-to-gif", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "output gif path")
	delayCS := fs.Int("delay-cs", 4, "frame delay in 10ms units")
	minFrames := fs.Int("min-frames", defaultMinFrames, "minimum required GIF frame count")
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := collectImagePaths(fs.Args())
	if err != nil {
		return err
	}
	stats, err := FramesToGIF(*outPath, paths, *delayCS, *minFrames)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(stats)
}

func cmdVerifyGIF(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify-gif", flag.ContinueOnError)
	fs.SetOutput(stderr)
	minFrames := fs.Int("min-frames", defaultMinFrames, "minimum required GIF frame count")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("verify-gif: expected one gif path")
	}
	stats, err := VerifyGIF(fs.Arg(0), *minFrames)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(stats)
}

func cmdRenderCast(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("render-cast", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fps := fs.Int("fps", 2, "frames per second")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("render-cast: expected <in.cast> <out.mjpeg>")
	}
	frames, err := RenderCastToMJPEG(fs.Arg(0), fs.Arg(1), *fps)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(map[string]int{"frames": frames, "fps": *fps})
}

func collectImagePaths(inputs []string) ([]string, error) {
	if len(inputs) == 1 {
		info, err := os.Stat(inputs[0])
		if err == nil && info.IsDir() {
			matches, globErr := filepath.Glob(filepath.Join(inputs[0], "*.png"))
			if globErr != nil {
				return nil, globErr
			}
			sort.Strings(matches)
			return matches, nil
		}
	}
	return inputs, nil
}

// MeasureBrightRatio counts luma >= threshold pixels across 8-bit grayscale PNG frames.
func MeasureBrightRatio(paths []string, threshold uint8, minFrames int, minRatio float64) (BrightStats, error) {
	if len(paths) < minFrames {
		return BrightStats{}, fmt.Errorf("bright-ratio: got %d frames, need at least %d", len(paths), minFrames)
	}
	var bright, total int64
	for _, p := range paths {
		gray, err := decodeGrayPNG(p)
		if err != nil {
			return BrightStats{}, err
		}
		b, t := countGrayFrame(gray, threshold)
		bright += b
		total += t
	}
	if total == 0 {
		return BrightStats{}, errors.New("bright-ratio: zero decoded pixels")
	}
	ratio := float64(bright) / float64(total)
	if ratio < minRatio {
		return BrightStats{}, fmt.Errorf("bright-ratio: %.4f below minimum %.4f", ratio, minRatio)
	}
	return BrightStats{
		Frames:           len(paths),
		BrightPixels:     bright,
		TotalPixels:      total,
		BrightRatio:      ratio,
		BrightRatioFixed: fmt.Sprintf("%.4f", ratio),
	}, nil
}

func decodeGrayPNG(path string) (*image.Gray, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	gray, ok := img.(*image.Gray)
	if !ok {
		return nil, fmt.Errorf("%s is %T, expected 8-bit grayscale", path, img)
	}
	return gray, nil
}

func countGrayFrame(gray *image.Gray, threshold uint8) (int64, int64) {
	b := gray.Bounds()
	w, h := b.Dx(), b.Dy()
	var bright int64
	for y := 0; y < h; y++ {
		row := gray.Pix[y*gray.Stride : y*gray.Stride+w]
		for _, lum := range row {
			if lum >= threshold {
				bright++
			}
		}
	}
	return bright, int64(w) * int64(h)
}

// FramesToGIF encodes PNG frames as a looping animated GIF and verifies decode.
func FramesToGIF(outPath string, paths []string, delayCS, minFrames int) (GIFStats, error) {
	if outPath == "" || delayCS <= 0 || len(paths) < minFrames {
		return GIFStats{}, fmt.Errorf("frames-to-gif: invalid args or frame count %d < %d", len(paths), minFrames)
	}
	selected, scaledDelay := sampleFrames(paths, maxGIFFrames, delayCS)
	anim := &gif.GIF{LoopCount: 0}
	for _, p := range selected {
		pal, err := encodePNGToPaletted(p, &plan9LUT)
		if err != nil {
			return GIFStats{}, err
		}
		anim.Image = append(anim.Image, pal)
		anim.Delay = append(anim.Delay, scaledDelay)
		anim.Disposal = append(anim.Disposal, gif.DisposalNone)
	}
	if err := writeGIFAtomic(outPath, anim); err != nil {
		return GIFStats{}, err
	}
	return VerifyGIF(outPath, minFrames)
}

var plan9LUT = buildPlan9LUT()

func sampleFrames(paths []string, limit, delayCS int) ([]string, int) {
	n := len(paths)
	if n <= limit {
		return paths, delayCS
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		idx := i * (n - 1) / (limit - 1)
		out = append(out, paths[idx])
	}
	scaled := int(math.Round(float64(delayCS) * float64(n) / float64(limit)))
	if scaled < 2 {
		scaled = 2
	}
	return out, scaled
}

func buildPlan9LUT() [32768]uint8 {
	var lut [32768]uint8
	pal := color.Palette(palette.Plan9)
	for r5 := 0; r5 < 32; r5++ {
		r8 := uint8((r5 << 3) | (r5 >> 2))
		for g5 := 0; g5 < 32; g5++ {
			g8 := uint8((g5 << 3) | (g5 >> 2))
			for b5 := 0; b5 < 32; b5++ {
				b8 := uint8((b5 << 3) | (b5 >> 2))
				lut[(r5<<10)|(g5<<5)|b5] = uint8(pal.Index(color.NRGBA{R: r8, G: g8, B: b8, A: 255}))
			}
		}
	}
	return lut
}

func encodePNGToPaletted(path string, lut *[32768]uint8) (*image.Paletted, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	bounds := src.Bounds()
	dst := image.NewPaletted(image.Rect(0, 0, bounds.Dx(), bounds.Dy()), palette.Plan9)
	rgba := image.NewRGBA(dst.Bounds())
	draw.Draw(rgba, rgba.Bounds(), src, bounds.Min, draw.Src)
	quantizeRGBA(rgba, dst, lut)
	return dst, nil
}

func quantizeRGBA(src *image.RGBA, dst *image.Paletted, lut *[32768]uint8) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := 0; y < h; y++ {
		sRow := src.Pix[y*src.Stride : y*src.Stride+w*4]
		dRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
		for x := 0; x < w; x++ {
			p := sRow[x*4:]
			key := ((int(p[0]) >> 3) << 10) | ((int(p[1]) >> 3) << 5) | (int(p[2]) >> 3)
			dRow[x] = lut[key]
		}
	}
}

func writeGIFAtomic(outPath string, anim *gif.GIF) error {
	dir := filepath.Dir(outPath)
	tmp, err := os.CreateTemp(dir, ".gif-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	encodeErr := gif.EncodeAll(tmp, anim)
	closeErr := tmp.Close()
	if encodeErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		return errors.Join(encodeErr, closeErr)
	}
	return os.Rename(tmpPath, outPath)
}

// VerifyGIF decodes all frames of an animated GIF and checks bounds/frame count.
func VerifyGIF(path string, minFrames int) (GIFStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return GIFStats{}, err
	}
	defer f.Close()
	decoded, err := gif.DecodeAll(f)
	if err != nil {
		return GIFStats{}, fmt.Errorf("decode gif %s: %w", path, err)
	}
	if len(decoded.Image) < minFrames || decoded.Config.Width <= 0 || decoded.Config.Height <= 0 {
		return GIFStats{}, fmt.Errorf("gif %s: %d frames (%dx%d), need >= %d", path, len(decoded.Image), decoded.Config.Width, decoded.Config.Height, minFrames)
	}
	return GIFStats{Frames: len(decoded.Image), Width: decoded.Config.Width, Height: decoded.Config.Height}, nil
}

type castHeader struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type castEvent struct {
	time float64
	text string
}

type termScreen struct {
	cols, rows int
	cx, cy     int
	lines      [][]byte
	inEsc      bool
	inCSI      bool
}

func newTermScreen(cols, rows int) *termScreen {
	lines := make([][]byte, rows)
	for i := range lines {
		lines[i] = blankRow(cols)
	}
	return &termScreen{cols: cols, rows: rows, lines: lines}
}

func blankRow(cols int) []byte {
	row := make([]byte, cols)
	for i := range row {
		row[i] = ' '
	}
	return row
}

func (s *termScreen) feed(text string) {
	for _, r := range text {
		s.feedRune(r)
	}
}

func (s *termScreen) feedRune(r rune) {
	if s.inCSI {
		if r >= 0x40 && r <= 0x7e {
			s.inCSI = false
		}
		return
	}
	if s.inEsc {
		s.inEsc = false
		s.inCSI = r == '['
		return
	}
	switch r {
	case '\x1b':
		s.inEsc = true
	case '\r':
		s.cx = 0
	case '\n':
		s.newline()
	case '\b':
		if s.cx > 0 {
			s.cx--
		}
	default:
		s.writePrintable(mapRune(r))
	}
}

func mapRune(r rune) byte {
	if r >= 0x20 && r <= 0x7e {
		return byte(r)
	}
	switch r {
	case '\u2014', '\u2013':
		return '-'
	case '\u00b7', '\u2026':
		return '.'
	case '\u2022':
		return '*'
	default:
		return '?'
	}
}

func (s *termScreen) newline() {
	if s.cy+1 < s.rows {
		s.cy++
		return
	}
	copy(s.lines, s.lines[1:])
	s.lines[s.rows-1] = blankRow(s.cols)
}

func (s *termScreen) writePrintable(ch byte) {
	if s.cx >= s.cols {
		s.cx = 0
		s.newline()
	}
	s.lines[s.cy][s.cx] = ch
	s.cx++
}

func (s *termScreen) renderImage() *image.RGBA {
	const cellW, cellH, pad = 11, 18, 12
	w, h := s.cols*cellW+pad*2, s.rows*cellH+pad*2
	bg := color.RGBA{R: 13, G: 17, B: 23, A: 255}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: bg}, image.Point{}, draw.Src)
	for row := 0; row < s.rows; row++ {
		fg := lineColor(string(s.lines[row]))
		y := pad + row*cellH
		for col := 0; col < s.cols; col++ {
			drawGlyph(img, pad+col*cellW, y, s.lines[row][col], fg)
		}
	}
	return img
}

func lineColor(trimmed string) color.RGBA {
	line := strings.TrimSpace(trimmed)
	switch {
	case strings.HasPrefix(line, "$ "):
		return color.RGBA{R: 121, G: 192, B: 255, A: 255}
	case strings.HasPrefix(line, "# "):
		return color.RGBA{R: 255, G: 166, B: 87, A: 255}
	case line == "[exit 0]":
		return color.RGBA{R: 126, G: 231, B: 135, A: 255}
	case strings.HasPrefix(line, "[exit "):
		return color.RGBA{R: 255, G: 161, B: 152, A: 255}
	default:
		return color.RGBA{R: 240, G: 246, B: 252, A: 255}
	}
}

func parseCast(castPath string) (int, int, []castEvent, error) {
	f, err := os.Open(castPath)
	if err != nil {
		return 0, 0, nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		return 0, 0, nil, errors.New("cast: empty file")
	}
	var hdr castHeader
	if err := json.Unmarshal(scanner.Bytes(), &hdr); err != nil || hdr.Width <= 0 || hdr.Height <= 0 {
		return 0, 0, nil, errors.New("cast: invalid header")
	}
	events, err := readCastEvents(scanner)
	return hdr.Width, hdr.Height, events, err
}

func readCastEvents(scanner *bufio.Scanner) ([]castEvent, error) {
	var events []castEvent
	for scanner.Scan() {
		var raw [3]json.RawMessage
		if err := json.Unmarshal(scanner.Bytes(), &raw); err != nil {
			return nil, err
		}
		var ts float64
		var kind, text string
		if json.Unmarshal(raw[0], &ts) != nil || json.Unmarshal(raw[1], &kind) != nil || json.Unmarshal(raw[2], &text) != nil || kind != "o" {
			return nil, errors.New("cast: invalid output event")
		}
		events = append(events, castEvent{time: ts, text: text})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, errors.New("cast: no events")
	}
	return events, nil
}

// RenderCastToMJPEG samples an asciinema v2 recording at fps and writes MJPEG.
func RenderCastToMJPEG(castPath, mjpegPath string, fps int) (int, error) {
	if fps <= 0 || fps > 30 {
		return 0, fmt.Errorf("render-cast: fps %d out of range", fps)
	}
	cols, rows, events, err := parseCast(castPath)
	if err != nil {
		return 0, err
	}
	out, err := os.Create(mjpegPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	screen := newTermScreen(cols, rows)
	duration := events[len(events)-1].time
	totalFrames := int(math.Ceil(duration*float64(fps))) + 1
	if totalFrames < defaultMinFrames {
		totalFrames = defaultMinFrames
	}
	return writeCastFrames(out, screen, events, fps, totalFrames)
}

func writeCastFrames(w io.Writer, screen *termScreen, events []castEvent, fps, totalFrames int) (int, error) {
	idx, changed := 0, true
	var cached []byte
	for frame := 0; frame < totalFrames; frame++ {
		t := float64(frame) / float64(fps)
		idx, changed = advanceCastScreen(screen, events, idx, t, changed)
		if changed || cached == nil {
			var err error
			if cached, err = encodeScreenJPEG(screen); err != nil {
				return 0, err
			}
			changed = false
		}
		if _, err := w.Write(cached); err != nil {
			return 0, err
		}
	}
	return totalFrames, nil
}

func advanceCastScreen(screen *termScreen, events []castEvent, idx int, t float64, changed bool) (int, bool) {
	for idx < len(events) && events[idx].time <= t {
		screen.feed(events[idx].text)
		idx++
		changed = true
	}
	return idx, changed
}

func encodeScreenJPEG(screen *termScreen) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, screen.renderImage(), &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
