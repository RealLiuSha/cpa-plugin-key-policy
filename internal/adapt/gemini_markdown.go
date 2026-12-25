package adapt

import (
	"bytes"
	"encoding/json"

	"cpa-key-policy/internal/jsonscan"
)

const (
	maxMarkdownAltBytes  = 1024
	maxMarkdownMIMEBytes = 64
)

type byteEdit struct {
	start, end  int
	replacement []byte
}

type rawMember struct {
	key string
	val []byte
}

type mdSegment struct {
	text     string
	mimeType string
	data     []byte
}

// extractGeminiMarkdownImages runs gemini_markdown_images on a Gemini
// GenerateContentResponse: non-thought candidates[].content.parts[].text
// entries carrying Markdown data-URI images (![alt](data:image/...;base64,...))
// are split into standard inlineData parts while preserving surrounding text
// and any extra fields (such as thoughtSignature) on the first image part.
//
// Edits are collected as byte spans over the raw candidates array and spliced
// once to avoid copying multi-megabyte base64 payloads across every JSON layer.
func extractGeminiMarkdownImages(doc map[string]json.RawMessage) bool {
	candidates := doc["candidates"]
	if len(candidates) == 0 || candidates[0] != '[' {
		return false
	}
	var edits []byteEdit
	readable := true
	err := jsonscan.Elements(candidates, func(cStart, cEnd int) bool {
		cand := candidates[cStart:cEnd]
		if !isObject(cand) {
			return true
		}
		contentStart, contentEnd, hasContent, ok := findObjectMemberSpan(cand, "content")
		if !ok {
			readable = false
			return false
		}
		if !hasContent {
			return true
		}
		content := cand[contentStart:contentEnd]
		if !isObject(content) {
			return true
		}
		partsStart, partsEnd, hasParts, ok := findObjectMemberSpan(content, "parts")
		if !ok {
			readable = false
			return false
		}
		if !hasParts {
			return true
		}
		parts := content[partsStart:partsEnd]
		if len(parts) == 0 || parts[0] != '[' {
			return true
		}
		partsBase := cStart + contentStart + partsStart
		if errParts := jsonscan.Elements(parts, func(pStart, pEnd int) bool {
			replacement, changed, okPart := rewriteGeminiPart(parts[pStart:pEnd])
			if !okPart {
				readable = false
				return false
			}
			if changed {
				edits = append(edits, byteEdit{
					start:       partsBase + pStart,
					end:         partsBase + pEnd,
					replacement: replacement,
				})
			}
			return true
		}); errParts != nil {
			readable = false
			return false
		}
		return readable
	})
	if err != nil || !readable || len(edits) == 0 {
		return false
	}
	newLen := len(candidates)
	for _, edit := range edits {
		newLen += len(edit.replacement) - (edit.end - edit.start)
	}
	out := make([]byte, 0, newLen)
	prev := 0
	for _, edit := range edits {
		out = append(out, candidates[prev:edit.start]...)
		out = append(out, edit.replacement...)
		prev = edit.end
	}
	out = append(out, candidates[prev:]...)
	doc["candidates"] = out
	return true
}

// findObjectMemberSpan locates the last occurrence of target inside obj and
// returns its value span relative to obj.
func findObjectMemberSpan(obj []byte, target string) (start, end int, found, ok bool) {
	readable := true
	err := jsonscan.Members(obj, func(rawKey []byte, vStart, vEnd int) bool {
		key, keyOK := unquoteKey(rawKey)
		if !keyOK {
			readable = false
			return false
		}
		if key == target {
			start, end, found = vStart, vEnd, true
		}
		return true
	})
	if err != nil || !readable {
		return 0, 0, false, false
	}
	return start, end, found, true
}

// rewriteGeminiPart inspects one Gemini part object. When it is a non-thought
// text-only part containing one or more valid Markdown image data URIs, it
// returns the comma-separated replacement part JSON objects (without outer
// brackets) for splicing directly into parts[].
func rewriteGeminiPart(part []byte) (replacement []byte, changed, ok bool) {
	if !isObject(part) {
		return nil, false, true
	}
	var textRaw []byte
	var isThought bool
	var nonNullPayload map[string]bool
	var extras []rawMember
	readable := true
	err := jsonscan.Members(part, func(rawKey []byte, vStart, vEnd int) bool {
		key, keyOK := unquoteKey(rawKey)
		if !keyOK {
			readable = false
			return false
		}
		val := part[vStart:vEnd]
		switch key {
		case "thought":
			isThought = bytes.Equal(val, []byte("true"))
		case "text":
			textRaw = val
		case "inlineData", "inline_data",
			"functionCall", "function_call",
			"functionResponse", "function_response",
			"fileData", "file_data",
			"executableCode", "executable_code",
			"codeExecutionResult", "code_execution_result":
			if bytes.Equal(val, []byte("null")) {
				if nonNullPayload != nil {
					delete(nonNullPayload, key)
				}
			} else {
				if nonNullPayload == nil {
					nonNullPayload = make(map[string]bool, 1)
				}
				nonNullPayload[key] = true
			}
		default:
			replaced := false
			for i := range extras {
				if extras[i].key == key {
					extras[i].val = val
					replaced = true
					break
				}
			}
			if !replaced {
				extras = append(extras, rawMember{key: key, val: val})
			}
		}
		return true
	})
	if err != nil || !readable {
		return nil, false, false
	}
	if isThought || len(nonNullPayload) > 0 || !isString(textRaw) {
		return nil, false, true
	}

	inner := textRaw[1 : len(textRaw)-1]
	// Pre-check on the raw JSON string token without decoding: encoders may
	// escape '/' as '\/' or '+'/'=' as '\u002b'/'\u003d', so avoid requiring
	// the trailing slash in the pre-check.
	if !bytes.Contains(inner, []byte("data:image")) && !bytes.Contains(inner, []byte("base64,")) {
		return nil, false, true
	}

	var textBytes []byte
	if bytes.IndexByte(inner, '\\') < 0 {
		textBytes = inner
	} else {
		var decoded string
		if err := json.Unmarshal(textRaw, &decoded); err != nil {
			return nil, false, false
		}
		textBytes = []byte(decoded)
	}

	segments, found := splitMarkdownImages(textBytes)
	if !found {
		return nil, false, true
	}

	// Pre-size once so multi-megabyte base64 data does not reallocate.
	size := len(segments)
	for _, seg := range segments {
		if seg.data != nil {
			size += 40 + len(seg.mimeType) + len(seg.data)
		} else {
			size += 12 + len(seg.text)
		}
	}
	for _, extra := range extras {
		size += 4 + len(extra.key) + len(extra.val)
	}
	out := make([]byte, 0, size)
	attachedExtras := false
	for i, seg := range segments {
		if i > 0 {
			out = append(out, ',')
		}
		if seg.data == nil {
			out = append(out, `{"text":`...)
			out = appendString(out, seg.text)
			out = append(out, '}')
			continue
		}
		out = append(out, `{"inlineData":{"mimeType":`...)
		out = appendString(out, seg.mimeType)
		out = append(out, `,"data":"`...)
		out = append(out, seg.data...)
		out = append(out, `"}`...)
		if !attachedExtras && len(extras) > 0 {
			for _, extra := range extras {
				out = append(out, ',')
				out = appendString(out, extra.key)
				out = append(out, ':')
				out = append(out, extra.val...)
			}
			attachedExtras = true
		}
		out = append(out, '}')
	}
	return out, true, true
}

// splitMarkdownImages scans text for Markdown image links carrying base64
// image data URIs: ![alt](data:image/<subtype>;base64,<data>). It anchors on
// "](data:" and searches backwards within a bounded window for the nearest
// "![", avoiding quadratic scans and preventing earlier non-data links from
// swallowing intermediate prose into alt text.
func splitMarkdownImages(text []byte) ([]mdSegment, bool) {
	const markerToken = "](data:"
	const base64Token = ";base64,"

	var segments []mdSegment
	found := false
	emitPos := 0
	searchPos := 0

	for searchPos < len(text) {
		rel := bytes.Index(text[searchPos:], []byte(markerToken))
		if rel < 0 {
			break
		}
		marker := searchPos + rel

		winStart := max(emitPos, marker-maxMarkdownAltBytes)
		altRel := bytes.LastIndex(text[winStart:marker], []byte("!["))
		if altRel < 0 {
			searchPos = marker + 2
			continue
		}
		imgStart := winStart + altRel
		if hasUnescapedByte(text[imgStart+2:marker], ']') {
			searchPos = marker + 2
			continue
		}

		uriStart := marker + len(markerToken)
		mimeLimit := min(len(text), uriStart+maxMarkdownMIMEBytes+len(base64Token))
		semiRel := bytes.Index(text[uriStart:mimeLimit], []byte(base64Token))
		if semiRel < 0 {
			searchPos = marker + 2
			continue
		}
		mimeType, ok := normalizeImageMIME(text[uriStart : uriStart+semiRel])
		if !ok {
			searchPos = marker + 2
			continue
		}

		b64Start := uriStart + semiRel + len(base64Token)
		closeRel := bytes.IndexByte(text[b64Start:], ')')
		if closeRel < 0 {
			searchPos = marker + 2
			continue
		}
		data, ok := normalizeBase64(text[b64Start : b64Start+closeRel])
		if !ok {
			searchPos = marker + 2
			continue
		}

		if lead := bytes.TrimSpace(text[emitPos:imgStart]); len(lead) > 0 {
			segments = append(segments, mdSegment{text: string(lead)})
		}
		segments = append(segments, mdSegment{mimeType: mimeType, data: data})
		found = true
		imgEnd := b64Start + closeRel + 1
		emitPos = imgEnd
		searchPos = imgEnd
	}

	if !found {
		return nil, false
	}
	if tail := bytes.TrimSpace(text[emitPos:]); len(tail) > 0 {
		segments = append(segments, mdSegment{text: string(tail)})
	}
	return segments, true
}

func hasUnescapedByte(b []byte, target byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' {
			i++
			continue
		}
		if b[i] == target {
			return true
		}
	}
	return false
}

// normalizeImageMIME validates an image/* MIME type token and returns it in
// lowercase ASCII.
func normalizeImageMIME(raw []byte) (string, bool) {
	if len(raw) <= len("image/") || len(raw) > maxMarkdownMIMEBytes {
		return "", false
	}
	buf := make([]byte, len(raw))
	for i, b := range raw {
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		buf[i] = b
	}
	if !bytes.HasPrefix(buf, []byte("image/")) {
		return "", false
	}
	subtype := buf[len("image/"):]
	if len(subtype) == 0 {
		return "", false
	}
	for _, b := range subtype {
		if !('a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '-' || b == '.' || b == '+') {
			return "", false
		}
	}
	return string(buf), true
}

// normalizeBase64 validates standard base64 data, stripping ASCII whitespace
// and appending '=' padding when omitted. Clean, padded payloads are returned
// as a zero-copy slice of raw.
func normalizeBase64(raw []byte) ([]byte, bool) {
	dataCount := 0
	padCount := 0
	hasWS := false
	for _, b := range raw {
		switch {
		case b == ' ' || b == '\t' || b == '\r' || b == '\n':
			hasWS = true
		case b == '=':
			padCount++
			if padCount > 2 {
				return nil, false
			}
		case isBase64DataByte(b):
			if padCount > 0 {
				return nil, false
			}
			dataCount++
		default:
			return nil, false
		}
	}
	if dataCount == 0 {
		return nil, false
	}
	neededPad := 0
	if padCount > 0 {
		if (dataCount+padCount)%4 != 0 {
			return nil, false
		}
	} else {
		switch dataCount % 4 {
		case 1:
			return nil, false
		case 2:
			neededPad = 2
		case 3:
			neededPad = 1
		}
	}
	if !hasWS && neededPad == 0 {
		return raw, true
	}
	out := make([]byte, 0, dataCount+padCount+neededPad)
	for _, b := range raw {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			out = append(out, b)
		}
	}
	for range neededPad {
		out = append(out, '=')
	}
	return out, true
}

func isBase64DataByte(b byte) bool {
	return 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '+' || b == '/'
}
