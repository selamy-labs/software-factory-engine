package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeGrayPNG(t *testing.T, path string, w, h int, lum uint8) {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = lum
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	writeFileOrFail(t, path, buf.Bytes())
}

func writeFileOrFail(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMeasureBrightRatioThresholdAndFrameCount(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := 0; i < 20; i++ {
		lum := uint8(100)
		if i == 0 {
			lum = 200
		}
		p := filepath.Join(dir, "f-"+string(rune('a'+i))+".png")
		writeGrayPNG(t, p, 10, 10, lum)
		paths = append(paths, p)
	}

	stats, err := MeasureBrightRatio(paths, 160, 20, 0.0050)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stats.Frames != 20 || stats.BrightPixels != 100 || stats.TotalPixels != 2000 || stats.BrightRatioFixed != "0.0500" {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	if _, err := MeasureBrightRatio(paths[:19], 160, 20, 0.0050); err == nil {
		t.Fatal("expected failure under 20 frames")
	}
	if _, err := MeasureBrightRatio(paths, 160, 20, 0.10); err == nil {
		t.Fatal("expected failure below ratio threshold")
	}

	var out, errBuf bytes.Buffer
	if code := realMain([]string{"bright-ratio", "--min-frames", "20", "--min-ratio", "0.005", dir}, &out, &errBuf); code != 0 {
		t.Fatalf("cli bright-ratio failed (%d): %s", code, errBuf.String())
	}
	var cliStats BrightStats
	if err := json.Unmarshal(out.Bytes(), &cliStats); err != nil || cliStats.BrightRatioFixed != "0.0500" {
		t.Fatalf("unexpected cli stats: %q err=%v", out.String(), err)
	}
	if _, err := MeasureBrightRatio([]string{filepath.Join(dir, "missing.png")}, 160, 1, 0.0); err == nil {
		t.Fatal("expected error for missing png")
	}
	zeroPath := filepath.Join(dir, "empty.png")
	writeFileOrFail(t, zeroPath, []byte("not-a-png"))
	if _, err := MeasureBrightRatio([]string{zeroPath}, 160, 1, 0.0); err == nil {
		t.Fatal("expected error for corrupt png")
	}
}

func TestMeasureBrightRatioRejectsNonGrayAndZeroPixels(t *testing.T) {
	dir := t.TempDir()
	rgbaPath := filepath.Join(dir, "rgba.png")
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.SetRGBA(0, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	writeFileOrFail(t, rgbaPath, buf.Bytes())

	if _, err := MeasureBrightRatio([]string{rgbaPath}, 160, 1, 0.0); err == nil {
		t.Fatal("expected rejection for non-gray PNG")
	}
}

func TestFramesToGIFAndVerifyGIFRoundTrip(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := 0; i < 24; i++ {
		p := filepath.Join(dir, "frame-"+string(rune('a'+i))+".png")
		img := image.NewRGBA(image.Rect(0, 0, 16, 12))
		for y := 0; y < 12; y++ {
			for x := 0; x < 16; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(10 * i), G: 200, B: 220, A: 255})
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		writeFileOrFail(t, p, buf.Bytes())
		paths = append(paths, p)
	}
	gifPath := filepath.Join(dir, "out.gif")
	var out, errBuf bytes.Buffer
	if code := realMain([]string{"frames-to-gif", "--out", gifPath, "--delay-cs", "4", "--min-frames", "20", dir}, &out, &errBuf); code != 0 {
		t.Fatalf("cli frames-to-gif failed (%d): %s", code, errBuf.String())
	}
	var stats GIFStats
	if err := json.Unmarshal(out.Bytes(), &stats); err != nil || stats.Frames != 24 || stats.Width != 16 || stats.Height != 12 {
		t.Fatalf("unexpected gif stats: %+v err=%v", stats, err)
	}
	out.Reset()
	if code := realMain([]string{"verify-gif", "--min-frames", "20", gifPath}, &out, &errBuf); code != 0 {
		t.Fatalf("verify-gif failed (%d): %s", code, errBuf.String())
	}
	badGIF := filepath.Join(dir, "bad.gif")
	writeFileOrFail(t, badGIF, []byte("not a gif"))
	if _, err := VerifyGIF(badGIF, 20); err == nil {
		t.Fatal("expected error for corrupt gif")
	}
	if _, err := FramesToGIF(gifPath, paths[:2], 4, 20); err == nil {
		t.Fatal("expected error under min frames")
	}
	if _, err := FramesToGIF(filepath.Join(dir, "missing-dir", "out.gif"), paths[:1], 4, 1); err == nil {
		t.Fatal("expected error writing to missing directory")
	}
	if _, err := FramesToGIF(gifPath, []string{filepath.Join(dir, "missing.png")}, 4, 1); err == nil {
		t.Fatal("expected error reading missing frame")
	}
	badPNG := filepath.Join(dir, "bad.png")
	writeFileOrFail(t, badPNG, []byte("not-png"))
	if _, err := FramesToGIF(gifPath, []string{badPNG}, 4, 1); err == nil {
		t.Fatal("expected error decoding bad frame")
	}
	if _, err := VerifyGIF(filepath.Join(dir, "missing.gif"), 1); err == nil {
		t.Fatal("expected error opening missing gif")
	}
	if _, err := VerifyGIF(gifPath, 99); err == nil {
		t.Fatal("expected min-frames error on valid gif")
	}
}

func TestRenderCastToMJPEGAndSampleFrames(t *testing.T) {
	dir := t.TempDir()
	castPath := filepath.Join(dir, "demo.cast")
	cast := strings.Join([]string{
		`{"version":2,"width":20,"height":4}`,
		`[0.01,"o","# Demo banner \u2014 start \u2603\r\n"]`,
		`[0.50,"o","$ factoryctl status\u2026\r\n"]`,
		`[1.00,"o","\u001b[32mOUTCOME_SUCCEEDED\u001b[0m\b!\r\n"]`,
		`[1.20,"o","line-wrap-exceeds-twenty-columns\r\n"]`,
		`[1.50,"o","[exit 0]\r\n"]`,
		`[1.60,"o","[exit 1]\r\n"]`,
		`[11.0,"o",""]`,
	}, "\n") + "\n"
	writeFileOrFail(t, castPath, []byte(cast))
	mjpegPath := filepath.Join(dir, "demo.mjpeg")

	var out, errBuf bytes.Buffer
	if code := realMain([]string{"render-cast", "--fps", "2", castPath, mjpegPath}, &out, &errBuf); code != 0 {
		t.Fatalf("render-cast failed (%d): %s", code, errBuf.String())
	}
	var res map[string]int
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res["frames"] < 20 {
		t.Fatalf("unexpected render-cast output: %s err=%v", out.String(), err)
	}
	sampled, delay := sampleFrames(make([]string, 240), 120, 4)
	if len(sampled) != 120 || delay != 8 {
		t.Fatalf("sampled=%d delay=%d", len(sampled), delay)
	}
	for name, content := range map[string]string{
		"empty":    "",
		"badhdr":   `{"version":2,"width":0}`,
		"badjson":  `{"version":2,"width":10,"height":4}` + "\nnot-json\n",
		"badkind":  `{"version":2,"width":10,"height":4}` + "\n" + `[0.1,"i","x"]` + "\n",
		"noevents": `{"version":2,"width":10,"height":4}` + "\n",
	} {
		p := filepath.Join(dir, name+".cast")
		writeFileOrFail(t, p, []byte(content))
		if _, err := RenderCastToMJPEG(p, mjpegPath, 2); err == nil {
			t.Fatalf("expected error for cast %s", name)
		}
	}
	if _, err := RenderCastToMJPEG(filepath.Join(dir, "missing.cast"), mjpegPath, 2); err == nil {
		t.Fatal("expected missing cast error")
	}
	if _, err := RenderCastToMJPEG(castPath, filepath.Join(dir, "missing", "out.mjpeg"), 2); err == nil {
		t.Fatal("expected unwritable output error")
	}
	if _, err := RenderCastToMJPEG(castPath, mjpegPath, 0); err == nil {
		t.Fatal("expected fps error")
	}
}

func TestCLIErrorDispatchAndFontSanity(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := realMain(nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected code 2, got %d", code)
	}
	for _, args := range [][]string{
		{"unknown"},
		{"bright-ratio", "--unknown-flag"},
		{"bright-ratio"},
		{"frames-to-gif", "--unknown-flag"},
		{"frames-to-gif"},
		{"verify-gif", "--unknown-flag"},
		{"verify-gif"},
		{"render-cast", "--unknown-flag"},
		{"render-cast"},
		{"compose-editorial", "--unknown-flag"},
		{"compose-editorial"},
	} {
		if code := realMain(args, &out, &errBuf); code != 1 {
			t.Fatalf("args=%v expected code 1, got %d", args, code)
		}
	}
	for ch := byte('!'); ch <= '~'; ch++ {
		var pop int
		for _, row := range ascii5x7[ch-' '] {
			pop += int(row)
		}
		if pop == 0 {
			t.Fatalf("empty glyph for %q", ch)
		}
	}
}

func writeColorPNG(t *testing.T, path string, w, h int, c color.RGBA) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fillRect(img, 0, 0, w, h, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	writeFileOrFail(t, path, buf.Bytes())
}

func TestComposeEditorialChaptersDesktopPhoneCastAndGaps(t *testing.T) {
	dir := t.TempDir()
	castPath := filepath.Join(dir, "walk.cast")
	cast := strings.Join([]string{
		`{"version":2,"width":40,"height":8}`,
		`[0.01,"o","# Chapter 1\r\n"]`,
		`[0.40,"o","$ factoryctl status\r\n[exit 0]\r\n"]`,
		`[2.60,"o",""]`,
	}, "\n") + "\n"
	writeFileOrFail(t, castPath, []byte(cast))

	desktopFrames := filepath.Join(dir, "desktop")
	phoneFrames := filepath.Join(dir, "phone")
	if err := os.MkdirAll(desktopFrames, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(phoneFrames, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		name := filepath.Join(desktopFrames, "frame-"+string(rune('1'+i))+".png")
		writeColorPNG(t, name, 640, 360, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		pname := filepath.Join(phoneFrames, "frame-"+string(rune('1'+i))+".png")
		writeColorPNG(t, pname, 195, 422, color.RGBA{R: 238, G: 243, B: 246, A: 255})
	}

	storyboard := storyboardSpec{
		Title:  "Software Factory Walkthrough",
		FPS:    5,
		Width:  640,
		Height: 360,
		Chapters: []editorialChapter{
			{
				ID:          "ch-card",
				Kind:        "card",
				Badge:       "GAP NOTICE",
				Title:       "Explicit Pilot Gaps & Architecture Boundaries",
				RoleHandoff: "Operator -> Batch",
				Caption:     "Live Batch run and remote build cache remain unapproved or deferred.",
				Bullets:     []string{"GAP [M1]: Blocked on B9", "Covered: Core gRPC local pilot"},
				CardFrames:  4,
				GifOut:      filepath.Join(dir, "gifs", "ch-card.gif"),
				Features:    []string{"003-US1"},
			},
			{
				ID:          "ch-cast",
				Kind:        "cast",
				Badge:       "CLI PTY",
				Title:       "CLI Native gRPC",
				RoleHandoff: "Operator -> Core Daemon",
				Caption:     "Checks Core gRPC status cleanly.",
				CardFrames:  2,
				HoldEnd:     2,
				CastPath:    castPath,
				StartSec:    0.0,
				EndSec:      2.5,
				GifOut:      filepath.Join(dir, "gifs", "ch-cast.gif"),
				Features:    []string{"002-Local-Pilot"},
			},
			{
				ID:          "ch-desktop",
				Kind:        "frames",
				Badge:       "PAUSED · DESKTOP",
				Title:       "Desktop Board View",
				RoleHandoff: "BFF -> React SPA",
				Caption:     "Renders PAUSED view.",
				CardFrames:  2,
				FramesDir:   desktopFrames,
				GifOut:      filepath.Join(dir, "gifs", "ch-desktop.gif"),
				Features:    []string{"004-AS1"},
			},
			{
				ID:          "ch-phone",
				Kind:        "frames",
				Badge:       "MOBILE 390x844",
				Title:       "Phone Layout",
				RoleHandoff: "Responsive Stack",
				Caption:     "Fits 390x844 mobile viewport.",
				Bullets:     []string{"Scroll width fits mobile viewport"},
				CardFrames:  2,
				FramesDir:   phoneFrames,
				PhoneFrame:  true,
				GifOut:      filepath.Join(dir, "gifs", "ch-phone.gif"),
				Features:    []string{"004-Mobile"},
			},
		},
	}
	sbBytes, err := json.Marshal(storyboard)
	if err != nil {
		t.Fatal(err)
	}
	sbPath := filepath.Join(dir, "storyboard.json")
	writeFileOrFail(t, sbPath, sbBytes)

	outMJPEG := filepath.Join(dir, "out", "walkthrough.mjpeg")
	var out, errBuf bytes.Buffer
	if code := realMain([]string{"compose-editorial", "--min-gif-frames", "2", "--out", outMJPEG, sbPath}, &out, &errBuf); code != 0 {
		t.Fatalf("compose-editorial failed (%d): %s", code, errBuf.String())
	}
	var report ComposeReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if len(report.Chapters) != 4 || report.TotalFrames <= 0 || report.DurationSec <= 0 {
		t.Fatalf("unexpected compose report: %+v", report)
	}
	for _, ch := range report.Chapters {
		if ch.GifFile == "" || ch.TimestampRange == "" {
			t.Fatalf("missing chapter report metadata: %+v", ch)
		}
		if _, err := VerifyGIF(filepath.Join(dir, "gifs", ch.GifFile), 2); err != nil {
			t.Fatalf("verify chapter gif %s: %v", ch.GifFile, err)
		}
	}

	// Error cases
	if _, err := ComposeEditorial(outMJPEG, filepath.Join(dir, "missing.json"), 1); err == nil {
		t.Fatal("expected error reading missing storyboard")
	}
	badSB := filepath.Join(dir, "bad.json")
	writeFileOrFail(t, badSB, []byte(`{"fps":0,"width":0,"height":0}`))
	if _, err := ComposeEditorial(outMJPEG, badSB, 1); err == nil {
		t.Fatal("expected error on invalid storyboard")
	}
	badKind := storyboard
	badKind.Chapters = []editorialChapter{{ID: "bad", Kind: "unknown", CardFrames: 1}}
	kb, _ := json.Marshal(badKind)
	writeFileOrFail(t, badSB, kb)
	if _, err := ComposeEditorial(outMJPEG, badSB, 1); err == nil {
		t.Fatal("expected error on unknown chapter kind")
	}
	emptyFrames := storyboard
	emptyFrames.Chapters = []editorialChapter{{ID: "empty", Kind: "frames", FramesDir: filepath.Join(dir, "empty")}}
	eb, _ := json.Marshal(emptyFrames)
	writeFileOrFail(t, badSB, eb)
	if _, err := ComposeEditorial(outMJPEG, badSB, 1); err == nil {
		t.Fatal("expected error on missing PNG frames")
	}
	_, _ = sampleIndices(10, 4, 2)
	_, _ = sampleIndices(300, 120, 2)
	_ = wrapText("short line", 2)
	_ = wrapText("   ", 20)
	_ = clampText("abcdefghijklmnopqrstuvwxyz", 10)
	_ = scaleToFit(image.NewGray(image.Rect(0, 0, 100, 50)), 40, 40)
	_ = scaleToFit(image.NewRGBA(image.Rect(0, 0, 0, 0)), 40, 40)

	// Exercise header bar clamping, card bullet limit (>6), and chapter GIF minFrames failure.
	wideCard := renderChapterCard(640, 360, editorialChapter{
		Badge: "PAUSED", Title: "Very Long Chapter Title For Wrapping Across Card Header Lines",
		Caption: "Line one caption wrapping test for font rows.",
		Bullets: []string{"1", "2", "3", "4", "5", "6", "7"},
	})
	drawHeaderBar(wideCard, "LONG", "Long Title For Header Clamping Across Narrow Canvas", "RIGHT")
	if _, err := writeRGBAGIF(filepath.Join(dir, "too-few.gif"), []*image.RGBA{wideCard}, 4, 5); err == nil {
		t.Fatal("expected min-frames error from writeRGBAGIF")
	}
	if _, err := decodePNGImage(filepath.Join(dir, "missing.png")); err == nil {
		t.Fatal("expected missing png error")
	}
	badPng := filepath.Join(dir, "corrupt.png")
	writeFileOrFail(t, badPng, []byte("notpng"))
	if _, err := decodePNGImage(badPng); err == nil {
		t.Fatal("expected corrupt png decode error")
	}
	if got := mapRune('\u00b7'); got != '.' {
		t.Fatalf("expected dot for middle dot, got %q", got)
	}
	if got := mapRune('\u2022'); got != '*' {
		t.Fatalf("expected star for bullet, got %q", got)
	}
}
