package codearts

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// NormalizeMessages validates only message content, never tool schemas, tool
// arguments or JSON embedded in text. URLs are forwarded without fetching them.
// Unchanged messages retain their JSON representation, including native tools.
func NormalizeMessages(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	var messages []json.RawMessage
	if len(trimmed) == 0 || trimmed[0] != '[' || json.Unmarshal(trimmed, &messages) != nil {
		return nil, contentError("codearts_unsupported_content")
	}
	changed := false
	for i, rawMessage := range messages {
		var message map[string]json.RawMessage
		if json.Unmarshal(rawMessage, &message) != nil || message == nil || hasDirectMedia(message) {
			return nil, contentError("codearts_unsupported_content")
		}
		content, exists := message["content"]
		content = bytes.TrimSpace(content)
		if !exists || bytes.Equal(content, []byte("null")) {
			continue
		}
		if len(content) > 0 && content[0] == '"' {
			var text string
			if json.Unmarshal(content, &text) != nil {
				return nil, contentError("codearts_unsupported_content")
			}
			continue
		}
		var parts []json.RawMessage
		if len(content) == 0 || content[0] != '[' || json.Unmarshal(content, &parts) != nil {
			return nil, contentError("codearts_unsupported_content")
		}
		messageChanged := false
		for j, rawPart := range parts {
			part, normalized, err := normalizeContentPart(rawPart)
			if err != nil {
				return nil, err
			}
			if normalized {
				parts[j] = part
				messageChanged = true
			}
		}
		if messageChanged {
			message["content"], _ = json.Marshal(parts)
			messages[i], _ = json.Marshal(message)
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	normalized, _ := json.Marshal(messages)
	return normalized, nil
}

func contentError(code string) *Error {
	return &Error{Kind: KindInvalidRequest, Code: code, Action: ActionFixRequest, Scope: ScopeRequest}
}

func hasDirectMedia(fields map[string]json.RawMessage) bool {
	for _, key := range []string{"image_url", "input_image", "image", "image_file", "images", "input_audio", "audio", "input_file", "file", "files", "file_id", "attachments", "video_url", "input_video", "video", "source"} {
		if _, exists := fields[key]; exists {
			return true
		}
	}
	return false
}

func normalizeContentPart(raw json.RawMessage) (json.RawMessage, bool, error) {
	var part map[string]json.RawMessage
	var kind string
	if json.Unmarshal(raw, &part) != nil || part == nil || json.Unmarshal(part["type"], &kind) != nil {
		return nil, false, contentError("codearts_unsupported_content")
	}
	switch kind {
	case "text", "input_text":
		var text string
		if hasDirectMedia(part) || json.Unmarshal(part["text"], &text) != nil || bytes.Equal(bytes.TrimSpace(part["text"]), []byte("null")) {
			return nil, false, contentError("codearts_unsupported_content")
		}
		if kind == "text" {
			return raw, false, nil
		}
		part["type"] = mustJSON("text")
		encoded, _ := json.Marshal(part)
		return encoded, true, nil
	case "image_url", "input_image":
		if _, exists := part["image_url"]; !exists {
			return nil, false, contentError("codearts_invalid_image")
		}
		for key := range part {
			if key != "type" && key != "image_url" && key != "detail" {
				return nil, false, contentError("codearts_unsupported_content")
			}
		}
		var imageURL string
		var detail string
		if json.Unmarshal(part["image_url"], &imageURL) != nil {
			if kind == "input_image" {
				return nil, false, contentError("codearts_invalid_image")
			}
			var object map[string]json.RawMessage
			if json.Unmarshal(part["image_url"], &object) != nil || object == nil || json.Unmarshal(object["url"], &imageURL) != nil {
				return nil, false, contentError("codearts_invalid_image")
			}
			for key := range object {
				if key != "url" && key != "detail" {
					return nil, false, contentError("codearts_unsupported_content")
				}
			}
			if rawDetail, exists := object["detail"]; exists {
				if json.Unmarshal(rawDetail, &detail) != nil || !validImageDetail(detail) {
					return nil, false, contentError("codearts_invalid_image")
				}
			}
		}
		if rawDetail, exists := part["detail"]; exists {
			var outerDetail string
			if json.Unmarshal(rawDetail, &outerDetail) != nil || !validImageDetail(outerDetail) || (detail != "" && detail != outerDetail) {
				return nil, false, contentError("codearts_invalid_image")
			}
			detail = outerDetail
		}
		if !validImageURL(imageURL) {
			return nil, false, contentError("codearts_invalid_image")
		}
		image := map[string]string{"url": imageURL}
		if detail != "" {
			image["detail"] = detail
		}
		encoded, _ := json.Marshal(struct {
			Type     string            `json:"type"`
			ImageURL map[string]string `json:"image_url"`
		}{"image_url", image})
		return encoded, true, nil
	default:
		return nil, false, contentError("codearts_unsupported_content")
	}
}

func validImageDetail(detail string) bool {
	return detail == "auto" || detail == "low" || detail == "high" || detail == "original"
}

func validImageURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\\") || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		return validImageDataURL(raw)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return false
		}
	}
	return true
}

// Validate headers and all base64 bytes with a streaming decoder. No decoded
// full-image allocation or image pixel decompression is required.
func validImageDataURL(raw string) bool {
	header, payload, ok := strings.Cut(raw, ",")
	if !ok || payload == "" {
		return false
	}
	format := strings.TrimPrefix(strings.ToLower(header), "data:image/")
	format, ok = strings.CutSuffix(format, ";base64")
	if !ok || (format != "png" && format != "jpeg" && format != "gif" && format != "webp") || !strings.HasPrefix(strings.ToLower(header), "data:image/") {
		return false
	}
	decoded := bufio.NewReader(base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(payload)))
	if format == "webp" {
		if !validWebP(decoded) {
			return false
		}
	} else {
		config, actual, err := image.DecodeConfig(decoded)
		if err != nil || actual != format || config.Width <= 0 || config.Height <= 0 {
			return false
		}
	}
	_, err := io.Copy(io.Discard, decoded)
	return err == nil
}

func validWebP(reader io.Reader) bool {
	var header [12]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil || string(header[:4]) != "RIFF" || string(header[8:]) != "WEBP" {
		return false
	}
	size := int64(binary.LittleEndian.Uint32(header[4:8]))
	if size <= 4 {
		return false
	}
	remaining, err := io.Copy(io.Discard, reader)
	return err == nil && remaining == size-4
}
