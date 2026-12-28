package providers

import (
	"fmt"
	"strconv"
	"strings"
)

// Endpoints carry TXT values as plain text. Zone files escape non-printable
// bytes in decimal, Route53 in octal.
const (
	zoneFileEscapeBase = 10
	route53EscapeBase  = 8

	maxTXTChunk = 255
)

// UnquoteTXT returns the plain text of a TXT value in the quoted form used by
// Route53 and Cloudflare. Values that are not fully quoted are already plain
// text and are returned unchanged.
func UnquoteTXT(value string) string {
	var chunks []string
	rest := strings.TrimSpace(value)
	for rest != "" {
		if rest[0] != '"' {
			return value
		}
		end := 1
		for end < len(rest) && rest[end] != '"' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(rest) {
			return value
		}
		chunks = append(chunks, rest[1:end])
		rest = strings.TrimSpace(rest[end+1:])
	}
	if chunks == nil {
		return value
	}
	return unescapeTXT(chunks, route53EscapeBase)
}

func quoteTXT(text string) string {
	return `"` + strings.Join(escapeTXT(text, route53EscapeBase), `" "`) + `"`
}

func unescapeTXT(chunks []string, base int) string {
	var out strings.Builder
	for _, chunk := range chunks {
		for i := 0; i < len(chunk); i++ {
			if chunk[i] != '\\' || i+1 == len(chunk) {
				out.WriteByte(chunk[i])
				continue
			}
			if i+3 < len(chunk) {
				if b, err := strconv.ParseUint(chunk[i+1:i+4], base, 8); err == nil {
					out.WriteByte(byte(b))
					i += 3
					continue
				}
			}
			i++
			out.WriteByte(chunk[i])
		}
	}
	return out.String()
}

// escapeTXT splits text into the 255-byte strings DNS allows and escapes each.
func escapeTXT(text string, base int) []string {
	format := `\%03d`
	if base == route53EscapeBase {
		format = `\%03o`
	}
	var chunks []string
	for {
		chunk := text[:min(len(text), maxTXTChunk)]
		var out strings.Builder
		for i := range len(chunk) {
			switch b := chunk[i]; {
			case b == '"' || b == '\\':
				out.WriteByte('\\')
				out.WriteByte(b)
			case b < ' ' || b > '~':
				_, _ = fmt.Fprintf(&out, format, b)
			default:
				out.WriteByte(b)
			}
		}
		chunks = append(chunks, out.String())
		text = text[len(chunk):]
		if text == "" {
			return chunks
		}
	}
}
