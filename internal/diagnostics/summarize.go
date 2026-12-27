package diagnostics

import (
	"strings"
	"unicode/utf8"
)

const maxSummarizedErrorRunes = 240

// SummarizeError turns an error into a concise single-line string suitable for
// diagnostic logs and UI retry messages. Logf additionally runs redact() before
// writing to disk.
func SummarizeError(err error) string {
	if err == nil {
		return ""
	}
	text := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(err.Error())
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > maxSummarizedErrorRunes {
		runes := []rune(text)
		return string(runes[:maxSummarizedErrorRunes]) + "…"
	}
	return text
}
