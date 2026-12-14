package datastream

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	uploadURLRelativePrefix = "./api/uploads/"
	uploadURLAbsolutePrefix = "/api/uploads/"
	maxSessionAttachmentCtx = 20
)

// FormatAttachmentURL builds a relative API URL for a workspace-relative upload path.
func FormatAttachmentURL(relPath string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(relPath, "\\", "/"))
	trimmed = strings.TrimLeft(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	segs := strings.Split(cleaned, "/")
	escaped := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	if len(escaped) == 0 {
		return ""
	}
	return uploadURLRelativePrefix + strings.Join(escaped, "/")
}

// ParseAttachmentURL extracts the workspace-relative path from an ./api/uploads/... or /api/uploads/... URL.
func ParseAttachmentURL(rawURL string) (string, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	var rest string
	switch {
	case strings.HasPrefix(trimmed, uploadURLRelativePrefix):
		rest = strings.TrimPrefix(trimmed, uploadURLRelativePrefix)
	case strings.HasPrefix(trimmed, uploadURLAbsolutePrefix):
		rest = strings.TrimPrefix(trimmed, uploadURLAbsolutePrefix)
	default:
		return "", false
	}
	if rest == "" {
		return "", false
	}
	rawSegs := strings.Split(rest, "/")
	segs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "" {
			return "", false
		}
		unescaped, err := url.PathUnescape(seg)
		if err != nil {
			return "", false
		}
		if unescaped == "" || unescaped == "." || unescaped == ".." || strings.ContainsAny(unescaped, "/\\") {
			return "", false
		}
		segs = append(segs, unescaped)
	}
	if len(segs) == 0 {
		return "", false
	}
	cleaned := path.Clean(strings.Join(segs, "/"))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

// FormatTurnContext builds the per-turn system time and workspace attachment context block
// appended transiently to the submitted user message.
func FormatTurnContext(now time.Time, turnAttachments, sessionAttachments []WorkspaceAttachment, supportsVision bool) string {
	return FormatTurnContextWithCapabilities(now, turnAttachments, sessionAttachments, supportsVision, false)
}

// FormatTurnContextWithCapabilities builds the per-turn system time and workspace attachment
// context block taking both vision and native audio model capabilities into account.
func FormatTurnContextWithCapabilities(now time.Time, turnAttachments, sessionAttachments []WorkspaceAttachment, supportsVision, supportsAudio bool) string {
	if now.IsZero() {
		now = time.Now()
	}
	zone, _ := now.Zone()
	var sb strings.Builder
	sb.WriteString("[System Time Context]\n")
	sb.WriteString(fmt.Sprintf("- Current local time: %s (%s, %s)\n", now.Format(time.RFC3339), now.Weekday().String(), zone))
	sb.WriteString(fmt.Sprintf("- Current UTC time: %s", now.UTC().Format(time.RFC3339)))

	turnSeen := make(map[string]struct{}, len(turnAttachments))
	if len(turnAttachments) > 0 {
		sb.WriteString("\n\n[Uploaded Attachments (This Turn)]")
		for _, att := range turnAttachments {
			if att.Path == "" {
				continue
			}
			turnSeen[att.Path] = struct{}{}
			sb.WriteByte('\n')
			sb.WriteString(formatAttachmentLine(att, true, supportsVision, supportsAudio))
		}
	}

	var earlier []WorkspaceAttachment
	earlierSeen := make(map[string]struct{}, len(sessionAttachments))
	for _, att := range sessionAttachments {
		if att.Path == "" {
			continue
		}
		if _, inTurn := turnSeen[att.Path]; inTurn {
			continue
		}
		if _, dup := earlierSeen[att.Path]; dup {
			continue
		}
		earlierSeen[att.Path] = struct{}{}
		earlier = append(earlier, att)
	}
	if len(earlier) > maxSessionAttachmentCtx {
		earlier = earlier[len(earlier)-maxSessionAttachmentCtx:]
	}
	if len(earlier) > 0 {
		sb.WriteString("\n\n[Workspace Attachments (Earlier in Session)]")
		for _, att := range earlier {
			sb.WriteByte('\n')
			sb.WriteString(formatAttachmentLine(att, false, supportsVision, supportsAudio))
		}
	}

	return sb.String()
}

func formatAttachmentLine(att WorkspaceAttachment, isThisTurn, supportsVision, supportsAudio bool) string {
	name := att.Name
	if name == "" {
		name = path.Base(att.Path)
	}
	mt := att.MediaType
	if mt == "" {
		mt = "application/octet-stream"
	}
	line := fmt.Sprintf("- %s -> workspace path: `%s` (%s, %s)", name, att.Path, mt, formatHumanBytes(att.SizeBytes))
	kind := strings.ToLower(strings.TrimSpace(att.Kind))
	isAudio := kind == "audio" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(mt)), "audio/")
	switch {
	case att.IsImage || kind == "image":
		if isThisTurn && supportsVision {
			line += "; image attached in vision input & saved in workspace"
		} else if isThisTurn {
			line += "; image saved in workspace — vision disabled, use read_image if available"
		} else {
			line += "; image saved in workspace — use read_image if needed"
		}
	case isAudio:
		if isThisTurn && supportsAudio {
			line += "; audio attached when native format is supported & saved in workspace"
		} else if strings.TrimSpace(att.Transcript) != "" {
			line += "; audio saved in workspace (transcript included in conversation)"
		} else if isThisTurn {
			line += "; audio saved in workspace — native audio input disabled"
		} else {
			line += "; audio saved in workspace"
		}
	}
	return line
}

func formatHumanBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kib = 1024
		mib = 1024 * kib
	)
	switch {
	case n < kib:
		return fmt.Sprintf("%d B", n)
	case n < mib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	}
}

// InjectUserTurnContext returns a shallow-cloned message slice with turnContext appended
// to the latest user message, leaving the caller's slice and parts unmutated.
func InjectUserTurnContext(msgs []UIMessage, turnContext string) []UIMessage {
	out := append([]UIMessage(nil), msgs...)
	tc := strings.TrimSpace(turnContext)
	if tc == "" || len(out) == 0 {
		return out
	}

	targetIdx := -1
	for i := len(out) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(out[i].Role), "user") {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return out
	}

	m := out[targetIdx]
	if len(m.Parts) > 0 {
		parts := make([]UIMessagePart, len(m.Parts), len(m.Parts)+1)
		copy(parts, m.Parts)
		partText := tc
		if m.TextContent() != "" {
			partText = "\n" + tc
		}
		parts = append(parts, UIMessagePart{
			Type: "text",
			Text: partText,
		})
		m.Parts = parts
	} else {
		existing := m.TextContent()
		combined := tc
		if existing != "" {
			combined = existing + "\n\n" + tc
		}
		raw, _ := json.Marshal(combined)
		m.Content = raw
	}
	out[targetIdx] = m
	return out
}
