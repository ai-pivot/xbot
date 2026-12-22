package tools

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.NRGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readImageToolCtx(workspace string) *ToolContext {
	return &ToolContext{
		Ctx:           nil,
		WorkingDir:    workspace,
		WorkspaceRoot: workspace,
		Channel:       "cli",
		ChatID:        "test",
	}
}

func TestReadTool_ImageLoadsInlineWhenVisionEnabled(t *testing.T) {
	prev := VisionEnabled()
	SetVisionEnabled(true)
	t.Cleanup(func() { SetVisionEnabled(prev) })

	ws := t.TempDir()
	imgPath := filepath.Join(ws, "score.png")
	if err := os.WriteFile(imgPath, makeTinyPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &ReadTool{}
	res, err := tool.Execute(readImageToolCtx(ws), `{"path":"score.png"}`)
	if err != nil {
		t.Fatalf("Read on PNG with vision enabled failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected non-error result, got: %s", res.Summary)
	}
	if len(res.Images) != 1 {
		t.Fatalf("expected 1 inline image, got %d (summary=%q)", len(res.Images), res.Summary)
	}
	if !strings.HasPrefix(res.Images[0].Ref, "/api/files/viewimg/") {
		t.Fatalf("unexpected image ref: %q", res.Images[0].Ref)
	}
	if !strings.Contains(res.Summary, "4×4") {
		t.Fatalf("expected dimensions in summary, got %q", res.Summary)
	}
}

func TestReadTool_ImageReturnsHintWhenVisionDisabled(t *testing.T) {
	prev := VisionEnabled()
	SetVisionEnabled(false)
	t.Cleanup(func() { SetVisionEnabled(prev) })

	ws := t.TempDir()
	imgPath := filepath.Join(ws, "score.png")
	if err := os.WriteFile(imgPath, makeTinyPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &ReadTool{}
	res, err := tool.Execute(readImageToolCtx(ws), `{"path":"score.png"}`)
	if err != nil {
		t.Fatalf("Read on PNG with vision disabled must return hint, not error: %v", err)
	}
	if len(res.Images) != 0 {
		t.Fatalf("vision disabled must not attach images, got %d", len(res.Images))
	}
	if !strings.Contains(res.Summary, "vision input is currently disabled") {
		t.Fatalf("unexpected summary: %q", res.Summary)
	}
}

func TestReadTool_PDFDoesNotFailWithBinaryError(t *testing.T) {
	prev := VisionEnabled()
	SetVisionEnabled(true)
	t.Cleanup(func() { SetVisionEnabled(prev) })

	ws := t.TempDir()
	pdfPath := filepath.Join(ws, "sample.pdf")
	// Minimal invalid PDF bytes with %PDF- magic + NUL byte to confirm we route
	// through PDF handling rather than hitting binaryFileError.
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n\x00dummy\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &ReadTool{}
	res, err := tool.Execute(readImageToolCtx(ws), `{"path":"sample.pdf"}`)
	if err != nil {
		t.Fatalf("Read on PDF must not fail with raw binary error: %v", err)
	}
	if !strings.Contains(res.Summary, "PDF") {
		t.Fatalf("expected PDF response, got %q", res.Summary)
	}
}
