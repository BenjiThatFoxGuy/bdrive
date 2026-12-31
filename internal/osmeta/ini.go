package osmeta

import (
	"encoding/binary"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// DecodeText returns a metadata text file as UTF-8. Windows writes desktop.ini
// as UTF-16 with a byte order mark.
func DecodeText(data []byte) string {
	var order binary.ByteOrder
	switch {
	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE:
		order = binary.LittleEndian
	case len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF:
		order = binary.BigEndian
	default:
		return strings.TrimPrefix(string(data), "\ufeff")
	}
	units := make([]uint16, (len(data)-2)/2)
	for i := range units {
		units[i] = order.Uint16(data[2+2*i:])
	}
	return string(utf16.Decode(units))
}

// EncodeUTF16 encodes text the way Windows expects a non-ASCII desktop.ini.
func EncodeUTF16(text string) []byte {
	out := []byte{0xFF, 0xFE}
	for _, unit := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

// IsASCII reports whether text needs no encoding.
func IsASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// INIValue returns a value, matching section and key without regard to case.
func INIValue(text, section, key string) string {
	in := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			in = strings.EqualFold(line[1:len(line)-1], section)
			continue
		}
		if name, value, ok := strings.Cut(line, "="); in && ok && strings.EqualFold(strings.TrimSpace(name), key) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// SetINIValue sets one key, or removes it when value is empty, and leaves every
// other line alone. A section emptied by a removal goes with it. The result is
// empty when nothing is left.
func SetINIValue(text, section, key, value, eol string) string {
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(text, "\r\n"), "\n") {
		lines = append(lines, strings.TrimRight(line, "\r"))
	}
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	start, end, at := -1, len(lines), -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if start >= 0 {
				end = i
				break
			}
			if strings.EqualFold(trimmed[1:len(trimmed)-1], section) {
				start = i
			}
			continue
		}
		if name, _, ok := strings.Cut(trimmed, "="); start >= 0 && ok && strings.EqualFold(strings.TrimSpace(name), key) {
			at = i
		}
	}
	switch {
	case value != "" && at >= 0:
		lines[at] = key + "=" + value
	case value != "" && start >= 0:
		lines = append(lines[:start+1], append([]string{key + "=" + value}, lines[start+1:]...)...)
	case value != "":
		lines = append(lines, "["+section+"]", key+"="+value)
	case at >= 0:
		lines = append(lines[:at], lines[at+1:]...)
		if strings.TrimSpace(strings.Join(lines[start+1:end-1], "")) == "" {
			lines = append(lines[:start], lines[end-1:]...)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, eol) + eol
}
