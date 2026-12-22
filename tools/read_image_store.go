package tools

// Internal image storage helpers used by Read (for inline image/PDF reading)
// and MCP image results. Persists validated image bytes under
// ~/.xbot/view_images/<uuid>.<ext> and returns a stable /api/files/viewimg/<id>
// reference that both the LLM image resolver and web UI serve directly.

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"xbot/config"
)

// viewImageMaxBytes caps the raw source image size for Read/MCP inline images.
const viewImageMaxBytes = 20 << 20 // 20MB

// viewImagesDir returns ~/.xbot/view_images (created on demand).
func viewImagesDir() (string, error) {
	dir := filepath.Join(config.XbotHome(), "view_images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create view_images dir: %w", err)
	}
	return dir, nil
}

// sniffImageExt detects the image format from magic bytes and returns the
// canonical extension ("" when not a recognized image).
func sniffImageExt(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "gif"
	case bytes.HasPrefix(data, []byte("BM")):
		return "bmp"
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return "tiff"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp"
	default:
		return ""
	}
}

// persistImageBytes validates raw image bytes (magic sniff, size cap, full
// decode), persists a copy under ~/.xbot/view_images/<uuid>.<ext>, and returns
// a ToolResult carrying the ImageInjection reference for Read / MCP image results.
func persistImageBytes(srcLabel string, data []byte) (*ToolResult, error) {
	ext := sniffImageExt(data)
	if ext == "" {
		return &ToolResult{
			Summary: fmt.Sprintf("Error: %s is not a recognized image (png/jpeg/gif/webp/bmp/tiff).", filepath.Base(srcLabel)),
			IsError: true,
		}, nil
	}
	if len(data) > viewImageMaxBytes {
		return &ToolResult{
			Summary: fmt.Sprintf("Error: image %s is %dMB — exceeds the 20MB source cap. Compress or downscale it first (e.g. via Shell + ImageMagick).", filepath.Base(srcLabel), len(data)>>20),
			IsError: true,
		}, nil
	}

	dims := image.Config{}
	if ext == "gif" {
		cfg, _, cerr := image.DecodeConfig(bytes.NewReader(data))
		if cerr != nil {
			return &ToolResult{
				Summary: fmt.Sprintf("Error: image %s is corrupted or truncated (%v) and cannot be decoded. Fix or regenerate the file before reading.", filepath.Base(srcLabel), cerr),
				IsError: true,
			}, nil
		}
		dims = cfg
	} else {
		img, _, derr := image.Decode(bytes.NewReader(data))
		if derr != nil {
			return &ToolResult{
				Summary: fmt.Sprintf("Error: image %s is corrupted or truncated (%v) and cannot be decoded. Fix or regenerate the file before reading.", filepath.Base(srcLabel), derr),
				IsError: true,
			}, nil
		}
		b := img.Bounds()
		dims = image.Config{Width: b.Dx(), Height: b.Dy()}
	}

	dir, err := viewImagesDir()
	if err != nil {
		return nil, err
	}
	id := uuid.New().String()
	stored := filepath.Join(dir, id+"."+ext)
	if err := os.WriteFile(stored, data, 0o644); err != nil {
		return nil, fmt.Errorf("persist image: %w", err)
	}

	name := filepath.Base(srcLabel)
	ref := "/api/files/viewimg/" + id + "." + ext
	sizeKB := (len(data) + 1023) >> 10
	dimPart := ""
	if dims.Width > 0 {
		dimPart = fmt.Sprintf(", %d×%d", dims.Width, dims.Height)
	}
	return &ToolResult{
		Summary: fmt.Sprintf("Image loaded: %s (%dKB%s).", name, sizeKB, dimPart),
		Detail:  fmt.Sprintf("source=%s\nstored=%s\nref=%s", srcLabel, stored, ref),
		Images: []ImageInjection{
			{Ref: ref, Label: name},
		},
	}, nil
}
