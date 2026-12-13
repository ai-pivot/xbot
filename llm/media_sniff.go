package llm

import (
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// MediaMetadata summarizes pure-Go inspected metadata for uploaded media files.
type MediaMetadata struct {
	Kind        string // "image" | "video" | "audio" | "pdf" | "file"
	MIMEType    string
	DurationSec float64
	SampleRate  int
	Channels    int
	Summary     string
}

// ClassifyMediaKind maps file extension and MIME type to a canonical media kind.
func ClassifyMediaKind(ext, mimeType string) string {
	ext = strings.ToLower(strings.TrimSpace(ext))
	mt := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tiff", ".tif", ".avif", ".heic":
		return "image"
	case ".mp4", ".mov", ".webm", ".mkv", ".avi", ".m4v":
		return "video"
	case ".mp3", ".wav", ".flac", ".m4a", ".aac", ".ogg", ".opus":
		return "audio"
	case ".pdf":
		return "pdf"
	}
	switch {
	case strings.HasPrefix(mt, "image/") && mt != "image/svg+xml":
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	case mt == "application/pdf":
		return "pdf"
	default:
		return "file"
	}
}

// CanonicalMediaMIME supplies reliable MIME types for common extensions even on minimal containers.
func CanonicalMediaMIME(ext, detected string) string {
	ext = strings.ToLower(strings.TrimSpace(ext))
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".flac":
		return "audio/flac"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".ogg":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	if detected != "" {
		return strings.Split(detected, ";")[0]
	}
	return "application/octet-stream"
}

// SniffMediaMetadata inspects container headers in pure Go (no external binaries / no CGO).
// Errors and unrecognized containers degrade gracefully without failing.
func SniffMediaMetadata(r io.ReadSeeker, filename, mimeType string) MediaMetadata {
	ext := strings.ToLower(filepath.Ext(filename))
	normMIME := CanonicalMediaMIME(ext, mimeType)
	meta := MediaMetadata{
		Kind:     ClassifyMediaKind(ext, normMIME),
		MIMEType: normMIME,
	}
	if r == nil {
		return meta
	}

	size := int64(0)
	if endPos, err := r.Seek(0, io.SeekEnd); err == nil {
		size = endPos
	}
	_, _ = r.Seek(0, io.SeekStart)

	switch {
	case ext == ".wav" || normMIME == "audio/wav" || normMIME == "audio/x-wav":
		sniffWAV(r, &meta)
	case ext == ".flac" || normMIME == "audio/flac":
		sniffFLAC(r, &meta)
	case ext == ".mp3" || normMIME == "audio/mpeg":
		sniffMP3(r, size, &meta)
	case ext == ".mp4" || ext == ".mov" || ext == ".m4a" || ext == ".m4v" ||
		normMIME == "video/mp4" || normMIME == "video/quicktime" || normMIME == "audio/mp4":
		sniffISOBMFF(r, size, &meta)
	}

	_, _ = r.Seek(0, io.SeekStart)
	meta.Summary = formatMediaMetaSummary(meta)
	return meta
}

func formatMediaMetaSummary(m MediaMetadata) string {
	var parts []string
	if m.DurationSec > 0 {
		parts = append(parts, fmt.Sprintf("duration=%.1fs", m.DurationSec))
	}
	if m.SampleRate > 0 {
		parts = append(parts, fmt.Sprintf("%dHz", m.SampleRate))
	}
	if m.Channels > 0 {
		parts = append(parts, fmt.Sprintf("%dch", m.Channels))
	}
	return strings.Join(parts, ", ")
}

func sniffWAV(r io.Reader, meta *MediaMetadata) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return
	}
	var byteRate uint32
	for i := 0; i < 64; i++ {
		var chunkHdr [8]byte
		if _, err := io.ReadFull(r, chunkHdr[:]); err != nil {
			break
		}
		chunkID := string(chunkHdr[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(chunkHdr[4:8]))
		if chunkSize < 0 {
			break
		}
		switch chunkID {
		case "fmt ":
			if chunkSize >= 16 {
				buf := make([]byte, chunkSize)
				if _, err := io.ReadFull(r, buf); err != nil {
					return
				}
				meta.Channels = int(binary.LittleEndian.Uint16(buf[2:4]))
				meta.SampleRate = int(binary.LittleEndian.Uint32(buf[4:8]))
				byteRate = binary.LittleEndian.Uint32(buf[8:12])
			} else {
				return
			}
		case "data":
			if byteRate > 0 {
				meta.DurationSec = float64(chunkSize) / float64(byteRate)
			}
			return
		default:
			if seeker, ok := r.(io.Seeker); ok {
				_, _ = seeker.Seek(chunkSize, io.SeekCurrent)
			} else {
				_, _ = io.CopyN(io.Discard, r, chunkSize)
			}
		}
		if chunkSize%2 == 1 {
			if seeker, ok := r.(io.Seeker); ok {
				_, _ = seeker.Seek(1, io.SeekCurrent)
			}
		}
	}
}

func sniffFLAC(r io.Reader, meta *MediaMetadata) {
	var marker [4]byte
	if _, err := io.ReadFull(r, marker[:]); err != nil || string(marker[:]) != "fLaC" {
		return
	}
	for i := 0; i < 16; i++ {
		var blkHdr [4]byte
		if _, err := io.ReadFull(r, blkHdr[:]); err != nil {
			return
		}
		isLast := (blkHdr[0] & 0x80) != 0
		blkType := blkHdr[0] & 0x7f
		blkLen := int(blkHdr[1])<<16 | int(blkHdr[2])<<8 | int(blkHdr[3])
		if blkType == 0 && blkLen >= 18 { // STREAMINFO
			buf := make([]byte, blkLen)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			sr := (int(buf[10]) << 12) | (int(buf[11]) << 4) | (int(buf[12]) >> 4)
			ch := ((int(buf[12]) >> 1) & 0x07) + 1
			totalSamples := (uint64(buf[13]&0x0f) << 32) |
				(uint64(buf[14]) << 24) | (uint64(buf[15]) << 16) |
				(uint64(buf[16]) << 8) | uint64(buf[17])
			meta.SampleRate = sr
			meta.Channels = ch
			if sr > 0 && totalSamples > 0 {
				meta.DurationSec = float64(totalSamples) / float64(sr)
			}
			return
		}
		if seeker, ok := r.(io.Seeker); ok {
			_, _ = seeker.Seek(int64(blkLen), io.SeekCurrent)
		} else {
			return
		}
		if isLast {
			break
		}
	}
}

func sniffMP3(r io.ReadSeeker, totalSize int64, meta *MediaMetadata) {
	offset := int64(0)
	var id3 [10]byte
	if _, err := io.ReadFull(r, id3[:]); err == nil && string(id3[:3]) == "ID3" {
		tagSize := (int64(id3[6]&0x7f) << 21) |
			(int64(id3[7]&0x7f) << 14) |
			(int64(id3[8]&0x7f) << 7) |
			int64(id3[9]&0x7f)
		offset = 10 + tagSize
		_, _ = r.Seek(offset, io.SeekStart)
	} else {
		_, _ = r.Seek(0, io.SeekStart)
	}
	scan := make([]byte, 8192)
	n, _ := io.ReadFull(r, scan)
	if n < 4 {
		return
	}
	scan = scan[:n]
	sampleRatesMPEG1 := [4]int{44100, 48000, 32000, 0}
	bitratesL3V1 := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	for i := 0; i+4 <= len(scan); i++ {
		if scan[i] == 0xff && (scan[i+1]&0xe0) == 0xe0 {
			verBits := (scan[i+1] >> 3) & 0x03
			layerBits := (scan[i+1] >> 1) & 0x03
			brIdx := (scan[i+2] >> 4) & 0x0f
			srIdx := (scan[i+2] >> 2) & 0x03
			chMode := (scan[i+3] >> 6) & 0x03
			if verBits == 1 || layerBits == 0 || brIdx == 0 || brIdx == 15 || srIdx == 3 {
				continue
			}
			sr := sampleRatesMPEG1[srIdx]
			switch verBits {
			case 2:
				sr /= 2
			case 0:
				sr /= 4
			}
			meta.SampleRate = sr
			if chMode == 3 {
				meta.Channels = 1
			} else {
				meta.Channels = 2
			}
			if verBits == 3 && layerBits == 1 && totalSize > offset {
				kbps := bitratesL3V1[brIdx]
				if kbps > 0 {
					meta.DurationSec = float64(totalSize-offset) * 8.0 / float64(kbps*1000)
				}
			}
			return
		}
	}
}

func sniffISOBMFF(r io.ReadSeeker, totalSize int64, meta *MediaMetadata) {
	walkISOBMFFBoxes(r, 0, totalSize, 0, meta)
}

func walkISOBMFFBoxes(r io.ReadSeeker, start, end int64, depth int, meta *MediaMetadata) bool {
	if depth > 4 || end <= start+8 {
		return false
	}
	pos := start
	for pos+8 <= end {
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return false
		}
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return false
		}
		size32 := binary.BigEndian.Uint32(hdr[0:4])
		boxType := string(hdr[4:8])
		boxSize := int64(size32)
		hdrLen := int64(8)
		switch boxSize {
		case 1:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return false
			}
			boxSize = int64(binary.BigEndian.Uint64(ext[:]))
			hdrLen = 16
		case 0:
			boxSize = end - pos
		}
		if boxSize < hdrLen || pos+boxSize > end {
			return false
		}
		payloadStart := pos + hdrLen
		payloadEnd := pos + boxSize
		switch boxType {
		case "moov":
			if walkISOBMFFBoxes(r, payloadStart, payloadEnd, depth+1, meta) {
				return true
			}
		case "mvhd":
			if payloadEnd-payloadStart >= 20 {
				var verFlag [4]byte
				if _, err := io.ReadFull(r, verFlag[:]); err == nil {
					version := verFlag[0]
					if version == 0 && payloadEnd-payloadStart >= 20 {
						var b [16]byte
						if _, err := io.ReadFull(r, b[:]); err == nil {
							timescale := binary.BigEndian.Uint32(b[8:12])
							dur := binary.BigEndian.Uint32(b[12:16])
							if timescale > 0 && dur > 0 {
								meta.DurationSec = float64(dur) / float64(timescale)
							}
							return true
						}
					} else if version == 1 && payloadEnd-payloadStart >= 28 {
						var b [28]byte
						if _, err := io.ReadFull(r, b[:]); err == nil {
							timescale := binary.BigEndian.Uint32(b[16:20])
							dur := binary.BigEndian.Uint64(b[20:28])
							if timescale > 0 && dur > 0 {
								meta.DurationSec = float64(dur) / float64(timescale)
							}
							return true
						}
					}
				}
			}
		}
		pos += boxSize
	}
	return false
}
