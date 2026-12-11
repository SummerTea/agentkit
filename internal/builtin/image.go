package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ReadImageTool reads a PNG, JPEG, GIF, or WebP image file inside rootDir,
// returning metadata JSON as text plus base64 image data for UI and vision models.
func ReadImageTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &MultimodalFuncTool{
		ToolName:     "read_image",
		ToolDesc:     "Read an image file (PNG, JPEG, GIF, WebP) inside the workspace directory, returning dimensions, MIME type, and image data for inspection.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"path": {Type: "string", Description: "Relative image path inside the workspace (e.g. docs/arch.png)"},
		}, "path"),
		Handler: func(ctx context.Context, args json.RawMessage) (*ToolOutput, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Path) == "" {
				return nil, errors.New("path is required")
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return nil, err
			}
			info, err := os.Stat(abs)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				return nil, fmt.Errorf("path %q is a directory", rel)
			}
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("path %q is not a regular file", rel)
			}
			if info.Size() > int64(opts.MaxImageBytes) {
				return nil, fmt.Errorf("image %q is %d bytes (exceeds limit %d bytes)", rel, info.Size(), opts.MaxImageBytes)
			}
			data, tooLarge, err := readFileUpTo(abs, int64(opts.MaxImageBytes))
			if err != nil {
				return nil, err
			}
			if tooLarge {
				return nil, fmt.Errorf("image %q exceeds limit %d bytes", rel, opts.MaxImageBytes)
			}

			mime := detectImageMime(rel, data)
			if mime == "" {
				return nil, fmt.Errorf("file %q is not a supported image (PNG, JPEG, GIF, WebP); detected %s", rel, http.DetectContentType(data))
			}
			w, h := decodeImageDimensions(mime, data)

			metaJSON, err := json.Marshal(map[string]any{
				"path":       rel,
				"mime_type":  mime,
				"width":      w,
				"height":     h,
				"size_bytes": info.Size(),
			})
			if err != nil {
				return nil, err
			}

			return &ToolOutput{
				Text: string(metaJSON),
				Images: []ToolImage{
					{
						Path:      rel,
						MimeType:  mime,
						Base64:    base64.StdEncoding.EncodeToString(data),
						Width:     w,
						Height:    h,
						SizeBytes: info.Size(),
					},
				},
			}, nil
		},
	}
}

func detectImageMime(relPath string, data []byte) string {
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) > 0 {
		ct := http.DetectContentType(data)
		switch ct {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			return ct
		}
	}
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".png":
		if len(data) == 0 || bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}) {
			return "image/png"
		}
	case ".jpg", ".jpeg":
		if len(data) == 0 || bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
			return "image/jpeg"
		}
	case ".gif":
		if len(data) == 0 || bytes.HasPrefix(data, []byte("GIF8")) {
			return "image/gif"
		}
	case ".webp":
		if len(data) == 0 {
			return "image/webp"
		}
	}
	return ""
}

func decodeImageDimensions(mime string, data []byte) (int, int) {
	if mime == "image/webp" {
		return decodeWebPDimensions(data)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func decodeWebPDimensions(data []byte) (int, int) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8 ":
		// Lossy VP8 bitstream: frame tag (3 bytes) + start code 0x9d 0x01 0x2a at offset 23..25.
		if len(data) >= 30 && data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
			h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
			return w, h
		}
	case "VP8L":
		// Lossless VP8L: signature 0x2f at offset 20, followed by 4 bytes encoding (width-1, height-1).
		if len(data) >= 25 && data[20] == 0x2f {
			bits := binary.LittleEndian.Uint32(data[21:25])
			w := int(bits&0x3fff) + 1
			h := int((bits>>14)&0x3fff) + 1
			return w, h
		}
	case "VP8X":
		// Extended VP8X: 24-bit width-1 at 24..26, height-1 at 27..29.
		if len(data) >= 30 {
			w := int(uint32(data[24])|uint32(data[25])<<8|uint32(data[26])<<16) + 1
			h := int(uint32(data[27])|uint32(data[28])<<8|uint32(data[29])<<16) + 1
			return w, h
		}
	}
	return 0, 0
}
