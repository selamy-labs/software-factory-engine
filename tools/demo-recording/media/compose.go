package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
)

type storyboardSpec struct {
	Title    string             `json:"title"`
	Subtitle string             `json:"subtitle"`
	FPS      int                `json:"fps"`
	Width    int                `json:"width"`
	Height   int                `json:"height"`
	Chapters []editorialChapter `json:"chapters"`
}

type editorialChapter struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // "card", "cast", or "frames"
	Badge       string   `json:"badge"`
	Title       string   `json:"title"`
	RoleHandoff string   `json:"role_handoff"`
	Caption     string   `json:"caption"`
	Bullets     []string `json:"bullets"`
	CardFrames  int      `json:"card_frames"`
	HoldEnd     int      `json:"hold_end_frames"`
	CastPath    string   `json:"cast_path"`
	StartSec    float64  `json:"start_sec"`
	EndSec      float64  `json:"end_sec"`
	FramesDir   string   `json:"frames_dir"`
	PhoneFrame  bool     `json:"phone_frame"`
	GifOut      string   `json:"gif_out"`
	Features    []string `json:"features"`
}

// ChapterReport describes exact composed chapter timings and chapter GIF verification.
type ChapterReport struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	App            string   `json:"app"`
	StartFrame     int      `json:"start_frame"`
	EndFrame       int      `json:"end_frame"`
	StartSec       float64  `json:"start_sec"`
	EndSec         float64  `json:"end_sec"`
	TimestampRange string   `json:"timestamp_range"`
	GifFile        string   `json:"gif_file,omitempty"`
	Features       []string `json:"features"`
}

// ComposeReport describes the composed MJPEG walkthrough and all chapter slices.
type ComposeReport struct {
	TotalFrames int             `json:"total_frames"`
	FPS         int             `json:"fps"`
	DurationSec float64         `json:"duration_sec"`
	Chapters    []ChapterReport `json:"chapters"`
}

func cmdComposeEditorial(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("compose-editorial", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "output mjpeg path")
	minGifFrames := fs.Int("min-gif-frames", defaultMinFrames, "minimum frames for chapter GIFs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *outPath == "" {
		return errors.New("compose-editorial: expected --out <out.mjpeg> <storyboard.json>")
	}
	report, err := ComposeEditorial(*outPath, fs.Arg(0), *minGifFrames)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(report)
}

// ComposeEditorial composes card/cast/video chapters into Factory-styled MJPEG and chapter GIFs.
func ComposeEditorial(outMJPEG, storyboardPath string, minGifFrames int) (ComposeReport, error) {
	spec, err := loadStoryboard(storyboardPath)
	if err != nil {
		return ComposeReport{}, err
	}
	if err := os.MkdirAll(filepath.Dir(outMJPEG), 0o755); err != nil {
		return ComposeReport{}, err
	}
	out, err := os.Create(outMJPEG)
	if err != nil {
		return ComposeReport{}, err
	}
	defer out.Close()

	report := ComposeReport{FPS: spec.FPS, Chapters: make([]ChapterReport, 0, len(spec.Chapters))}
	delayCS := max(2, 100/spec.FPS)
	frameCursor := 0
	for _, ch := range spec.Chapters {
		chFrames, err := renderChapterFrames(spec, ch)
		if err != nil {
			return ComposeReport{}, fmt.Errorf("chapter %s: %w", ch.ID, err)
		}
		gifRel, err := writeOptionalChapterGIF(ch.GifOut, chFrames, delayCS, minGifFrames)
		if err != nil {
			return ComposeReport{}, err
		}
		if err := appendMJPEGFrames(out, chFrames); err != nil {
			return ComposeReport{}, err
		}
		rep := makeChapterReport(ch, frameCursor, frameCursor+len(chFrames), spec.FPS, gifRel)
		report.Chapters = append(report.Chapters, rep)
		frameCursor += len(chFrames)
	}
	report.TotalFrames = frameCursor
	report.DurationSec = math.Round(float64(frameCursor)/float64(spec.FPS)*100) / 100
	return report, nil
}

func loadStoryboard(path string) (storyboardSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return storyboardSpec{}, err
	}
	var spec storyboardSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return storyboardSpec{}, err
	}
	if spec.FPS <= 0 || spec.Width <= 0 || spec.Height <= 0 || len(spec.Chapters) == 0 {
		return storyboardSpec{}, errors.New("storyboard: fps, width, height, and chapters required")
	}
	return spec, nil
}

func renderChapterFrames(spec storyboardSpec, ch editorialChapter) ([]*image.RGBA, error) {
	var frames []*image.RGBA
	if ch.CardFrames > 0 {
		card := renderChapterCard(spec.Width, spec.Height, ch)
		for i := 0; i < ch.CardFrames; i++ {
			frames = append(frames, card)
		}
	}
	switch ch.Kind {
	case "card":
		return ensureNonEmptyChapter(frames)
	case "cast":
		castFrames, err := renderCastSlice(spec.Width, spec.Height, spec.FPS, ch)
		if err != nil {
			return nil, err
		}
		frames = append(frames, castFrames...)
	case "frames":
		vidFrames, err := renderVideoFrames(spec.Width, spec.Height, ch)
		if err != nil {
			return nil, err
		}
		frames = append(frames, vidFrames...)
	default:
		return nil, fmt.Errorf("unknown chapter kind %q", ch.Kind)
	}
	for i := 0; i < ch.HoldEnd && len(frames) > 0; i++ {
		frames = append(frames, frames[len(frames)-1])
	}
	return ensureNonEmptyChapter(frames)
}

func ensureNonEmptyChapter(frames []*image.RGBA) ([]*image.RGBA, error) {
	if len(frames) == 0 {
		return nil, errors.New("rendered zero frames")
	}
	return frames, nil
}

func renderCastSlice(w, h, fps int, ch editorialChapter) ([]*image.RGBA, error) {
	cols, rows, events, err := parseCast(ch.CastPath)
	if err != nil {
		return nil, err
	}
	endSec := ch.EndSec
	if endSec <= 0 {
		endSec = events[len(events)-1].time
	}
	screen := newTermScreen(cols, rows)
	idx := 0
	for idx < len(events) && events[idx].time < ch.StartSec {
		screen.feed(events[idx].text)
		idx++
	}
	var frames []*image.RGBA
	total := int(math.Ceil((endSec - ch.StartSec) * float64(fps)))
	if total < 1 {
		total = 1
	}
	var cached *image.RGBA
	changed := true
	for i := 0; i < total; i++ {
		t := ch.StartSec + float64(i)/float64(fps) + 0.02
		idx, changed = advanceCastScreen(screen, events, idx, t, changed)
		if changed || cached == nil {
			cached = composeDesktopFrame(screen.renderImage(), w, h, ch, formatStamp(t))
			changed = false
		}
		frames = append(frames, cached)
	}
	return frames, nil
}

func renderVideoFrames(w, h int, ch editorialChapter) ([]*image.RGBA, error) {
	matches, err := filepath.Glob(filepath.Join(ch.FramesDir, "*.png"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no PNG frames in %s", ch.FramesDir)
	}
	frames := make([]*image.RGBA, 0, len(matches))
	label := "DESKTOP"
	if ch.PhoneFrame {
		label = "PHONE 390x844"
	}
	for _, path := range matches {
		src, err := decodePNGImage(path)
		if err != nil {
			return nil, err
		}
		if ch.PhoneFrame {
			frames = append(frames, composePhoneFrame(src, w, h, ch, label))
		} else {
			frames = append(frames, composeDesktopFrame(src, w, h, ch, label))
		}
	}
	return frames, nil
}

func writeOptionalChapterGIF(gifOut string, frames []*image.RGBA, delayCS, minFrames int) (string, error) {
	if gifOut == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(gifOut), 0o755); err != nil {
		return "", err
	}
	if _, err := writeRGBAGIF(gifOut, frames, delayCS, minFrames); err != nil {
		return "", err
	}
	return filepath.Base(gifOut), nil
}

func appendMJPEGFrames(w io.Writer, frames []*image.RGBA) error {
	var prev *image.RGBA
	var cached []byte
	for _, f := range frames {
		if f != prev || cached == nil {
			var err error
			if cached, err = encodeJPEGBytes(f); err != nil {
				return err
			}
			prev = f
		}
		if _, err := w.Write(cached); err != nil {
			return err
		}
	}
	return nil
}

func makeChapterReport(ch editorialChapter, startFrame, endFrame, fps int, gifRel string) ChapterReport {
	startSec := math.Round(float64(startFrame)/float64(fps)*10) / 10
	endSec := math.Round(float64(endFrame)/float64(fps)*10) / 10
	return ChapterReport{
		ID:             ch.ID,
		Title:          ch.Title,
		App:            ch.Badge,
		StartFrame:     startFrame,
		EndFrame:       endFrame,
		StartSec:       startSec,
		EndSec:         endSec,
		TimestampRange: formatStamp(startSec) + "-" + formatStamp(endSec),
		GifFile:        gifRel,
		Features:       ch.Features,
	}
}

func formatStamp(sec float64) string {
	whole := int(math.Round(sec))
	if whole < 0 {
		whole = 0
	}
	return fmt.Sprintf("%02d:%02d", whole/60, whole%60)
}
