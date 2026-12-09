package attachment

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Redacted replaces attachment content in diagnostics.
const Redacted = "[redacted]"

// envelopeOpenRe matches the opening line of a TXTEnvelope.
var envelopeOpenRe = regexp.MustCompile(`<(document-[^\s<>/]+)>\n`)

// Redaction is application data that request logs keep out, as they keep
// attachments out: the bodies of <Envelope>\n…\n</Envelope> envelopes, and the
// arguments of calls to Tools.
type Redaction struct {
	Envelope string
	Tools    []string
}

var (
	redactionsMu sync.RWMutex
	redactions   []Redaction
)

// RegisterRedaction adds r to what RedactPayloads replaces.
func RegisterRedaction(r Redaction) {
	redactionsMu.Lock()
	defer redactionsMu.Unlock()
	redactions = append(redactions, r)
}

func registered() []Redaction {
	redactionsMu.RLock()
	defer redactionsMu.RUnlock()
	return redactions
}

// RedactPayloads returns a provider request, as JSON, with the content of its
// attachments replaced, for logging: data URIs, base64 sources, input audio,
// the bodies of text envelopes, and what RegisterRedaction added. The request
// sent to the model is unchanged.
func RedactPayloads(data []byte) []byte {
	if !bytes.Contains(data, []byte("data:")) && !bytes.Contains(data, []byte(`"base64"`)) &&
		!bytes.Contains(data, []byte(`"input_audio"`)) && !bytes.Contains(data, []byte("document-")) &&
		!slices.ContainsFunc(registered(), func(r Redaction) bool { return mentions(data, r) }) {
		return data
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return []byte("<invalid JSON>")
	}
	redacted, err := json.Marshal(redactValue(value))
	if err != nil {
		return []byte("<invalid JSON>")
	}
	return redacted
}

// mentions reports whether data may hold what r redacts. Names are matched
// unquoted: encoders may escape "<".
func mentions(data []byte, r Redaction) bool {
	if r.Envelope != "" && bytes.Contains(data, []byte(r.Envelope)) {
		return true
	}
	return slices.ContainsFunc(r.Tools, func(name string) bool { return bytes.Contains(data, []byte(name)) })
}

// redactsArguments reports whether calls to the tool name are redacted.
func redactsArguments(name string) bool {
	return slices.ContainsFunc(registered(), func(r Redaction) bool { return slices.Contains(r.Tools, name) })
}

func redactValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		// A tool call: {"name", "arguments"} (OpenAI) or {"name", "input"}
		// (Anthropic). A tool definition has neither.
		if name, ok := v["name"].(string); ok && redactsArguments(name) {
			for _, key := range []string{"arguments", "input"} {
				if _, ok := v[key]; ok {
					v[key] = Redacted
				}
			}
		}
		if _, ok := v["data"].(string); ok && v["type"] == "base64" {
			v["data"] = Redacted
		}
		if audio, ok := v["input_audio"].(map[string]any); ok {
			if _, ok := audio["data"].(string); ok {
				audio["data"] = Redacted
			}
		}
		for key, field := range v {
			v[key] = redactValue(field)
		}
	case []any:
		for i, field := range v {
			v[i] = redactValue(field)
		}
	case string:
		return redactString(v)
	}
	return value
}

func redactString(s string) string {
	if len(s) >= len("data:") && strings.EqualFold(s[:len("data:")], "data:") {
		header, _, ok := strings.Cut(s, ",")
		if !ok {
			return "data:" + Redacted
		}
		return header + "," + Redacted
	}
	for _, r := range registered() {
		if r.Envelope != "" {
			s = redactEnvelope(s, r.Envelope)
		}
	}
	if !strings.Contains(s, "<document-") {
		return s
	}
	var b strings.Builder
	for {
		loc := envelopeOpenRe.FindStringSubmatchIndex(s)
		if loc == nil {
			break
		}
		end := strings.Index(s[loc[1]:], "\n</"+s[loc[2]:loc[3]]+">")
		if end < 0 {
			break
		}
		b.WriteString(s[:loc[1]])
		b.WriteString(Redacted)
		s = s[loc[1]+end:]
	}
	b.WriteString(s)
	return b.String()
}

// redactEnvelope replaces the bodies of the <tag> envelopes of s.
func redactEnvelope(s, tag string) string {
	open, closing := "<"+tag+">\n", "\n</"+tag+">"
	var b strings.Builder
	for {
		start := strings.Index(s, open)
		if start < 0 {
			break
		}
		body := start + len(open)
		end := strings.Index(s[body:], closing)
		if end < 0 {
			break
		}
		b.WriteString(s[:body])
		b.WriteString(Redacted)
		s = s[body+end:]
	}
	b.WriteString(s)
	return b.String()
}
