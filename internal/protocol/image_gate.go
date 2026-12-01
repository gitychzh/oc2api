package protocol

import (
	"encoding/base64"
	"fmt"
	"strings"

	"opencode2api/internal/jsonutil"
)

// Local inline-image gate.
//
// The free tier's upstream decodes exactly four image containers — webp, png,
// jpeg and gif — and it sniffs the bytes rather than trusting the declared
// media type (a webp payload labelled image/png is accepted; one labelled
// application/octet-stream is not even parsed as a data URI). Anything else,
// most often a phone camera's HEIC or a web-saved AVIF, comes back as a 400
// after the request has already travelled through a proxy exit and consumed
// one of its attempts. Sniffing the magic bytes here turns that into an
// instant, locally attributable rejection that names the actual container, the
// same trade the local prompt gate made: refuse early what the upstream will
// refuse anyway.
//
// The gate only ever looks at the first bytes of an image payload — never at
// surrounding message text — so it stays within the logging red line.

// upstreamImageFormats mirrors the upstream's decoder set; the error text
// quotes it verbatim so a rejected client knows what to convert to.
const upstreamImageFormats = "webp, png, jpeg and gif"

// sniffImageFormat reports the container the payload's magic bytes belong to.
// ok is true only for the formats the upstream can decode; a recognized but
// unsupported container is returned by name so the error can say exactly what
// arrived instead of a generic "invalid".
func sniffImageFormat(data []byte) (format string, ok bool) {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "png", true
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "jpeg", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "gif", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp", true
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		// ISO-BMFF: HEIF family (HEIC/HEIF) and AVIF share this container;
		// the brand at offset 8 names which one.
		brand := string(data[8:12])
		switch {
		case brand == "avif" || brand == "avis":
			return "avif", false
		case brand == "heic" || brand == "heix" || brand == "hevc" || brand == "hevx" || brand == "mif1" || brand == "msf1":
			return "heic/heif", false
		}
		return "iso-bmff (" + brand + ")", false
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "bmp", false
	case len(data) >= 4 && (string(data[:4]) == "II*\x00" || string(data[:4]) == "MM\x00*"):
		return "tiff", false
	default:
		return "unrecognized", false
	}
}

// sniffImageDataURI validates a data URI the way the upstream will: only
// base64 payloads carry sniffable bytes, and only an image/ header is an
// image at all. A URI this gate cannot judge (percent-encoded data, a
// non-image MIME) passes through untouched.
func sniffImageDataURI(url string) error {
	header, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ",")
	if !ok || !strings.HasPrefix(strings.ToLower(url), "data:") {
		return nil
	}
	media, base64Flag := strings.CutSuffix(strings.ToLower(header), ";base64")
	if !base64Flag || !strings.HasPrefix(media, "image/") || data == "" {
		return nil
	}
	head, err := base64.StdEncoding.DecodeString(data[:min(len(data), 96)])
	if err != nil {
		return fmt.Errorf("inline image is not valid base64")
	}
	format, ok := sniffImageFormat(head)
	if ok {
		return nil
	}
	return fmt.Errorf("inline image is %s, which the upstream cannot decode; convert it to %s, or send it as a URL it can fetch",
		format, upstreamImageFormats)
}

// validateInlineImages walks a prepared upstream body and rejects any inline
// image whose bytes are not in the upstream's decoder set. It runs on the
// output body, after conversion, so all three protocol shapes — and the
// pass-through clones that never touch the bridge — are covered by one walk.
// A body the walker does not recognize is passed through unchanged: this gate
// must never reject a request it cannot parse.
func validateInlineImages(protocol Protocol, body map[string]any) error {
	if body == nil {
		return nil
	}
	switch protocol {
	case Chat:
		return walkChatMessages(body["messages"])
	case Responses:
		return walkResponsesInput(body["input"])
	case Anthropic:
		if err := walkAnthropicBlocks(body["system"]); err != nil {
			return err
		}
		return walkAnthropicMessages(body["messages"])
	default:
		return nil
	}
}

func imageGateError(message string, index int) error {
	return fmt.Errorf("messages[%d]: %s", index, message)
}

// walkChatParts checks one Chat content value (string, single part or array).
func walkChatParts(value any, index int) error {
	parts, ok := value.([]any)
	if !ok {
		return nil
	}
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok || jsonutil.StringAt(part, "type") != "image_url" {
			continue
		}
		url := jsonutil.FirstString(jsonutil.StringAt(part, "image_url", "url"), jsonutil.StringAt(part, "image_url"))
		if err := sniffImageDataURI(url); err != nil {
			return imageGateError(err.Error(), index)
		}
	}
	return nil
}

func walkChatMessages(value any) error {
	messages, ok := value.([]any)
	if !ok {
		return nil
	}
	for i, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if err := walkChatParts(message["content"], i); err != nil {
			return err
		}
	}
	return nil
}

// walkResponsesItems checks Responses input items; images arrive as
// input_image parts whose image_url is a plain string.
func walkResponsesItems(items []any) error {
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := item["content"].([]any)
		if !ok {
			continue
		}
		for _, partRaw := range parts {
			part, ok := partRaw.(map[string]any)
			if !ok || jsonutil.StringAt(part, "type") != "input_image" {
				continue
			}
			if err := sniffImageDataURI(jsonutil.StringAt(part, "image_url")); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkResponsesInput(value any) error {
	switch value := value.(type) {
	case string:
		return nil
	case []any:
		return walkResponsesItems(value)
	default:
		return nil
	}
}

// walkAnthropicBlocks checks Anthropic content blocks, including the images a
// tool_result carries; base64 sources are sniffed, URL sources are left to the
// upstream's fetcher.
func walkAnthropicBlocks(value any) error {
	for _, raw := range jsonutil.AsSlice(value) {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch jsonutil.StringAt(part, "type") {
		case "image":
			source := jsonutil.MapAt(part, "source")
			if jsonutil.StringAt(source, "type") != "base64" {
				continue
			}
			data := jsonutil.StringAt(source, "data")
			if data == "" {
				continue
			}
			head, err := base64.StdEncoding.DecodeString(data[:min(len(data), 96)])
			if err != nil {
				return fmt.Errorf("inline image is not valid base64")
			}
			format, ok := sniffImageFormat(head)
			if ok {
				continue
			}
			return fmt.Errorf("inline image is %s, which the upstream cannot decode; convert it to %s, or send it as a URL it can fetch",
				format, upstreamImageFormats)
		case "tool_result":
			if err := walkAnthropicBlocks(part["content"]); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkAnthropicMessages(value any) error {
	messages, ok := value.([]any)
	if !ok {
		return nil
	}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if err := walkAnthropicBlocks(message["content"]); err != nil {
			return err
		}
	}
	return nil
}
