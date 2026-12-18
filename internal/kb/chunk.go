package kb

import (
	"encoding/csv"
	"fmt"
	"strings"

	"tone/internal/store"
)

const (
	DefaultChunkMaxRunes     = 360
	DefaultChunkOverlapRunes = 64
)

// ChunkOptions configures sliding-window chunking parameters.
type ChunkOptions struct {
	MaxRunes     int `json:"max_runes,omitempty"`
	OverlapRunes int `json:"overlap_runes,omitempty"`
}

func (o ChunkOptions) normalized() (int, int) {
	maxR := o.MaxRunes
	if maxR <= 0 {
		maxR = DefaultChunkMaxRunes
	}
	if maxR < 80 {
		maxR = 80
	}
	overlap := o.OverlapRunes
	if overlap < 0 {
		overlap = 0
	}
	if overlap == 0 && o.OverlapRunes == 0 {
		overlap = DefaultChunkOverlapRunes
	}
	if overlap >= maxR/2 {
		overlap = maxR / 4
	}
	return maxR, overlap
}

// ChunkDocument parses markdown, txt, csv, or faq documents into indexed KBChunk slices.
// FAQ pairs remain atomic single chunks; markdown preserves heading context; txt/markdown
// use sentence-aware sliding-window chunking (~360 runes, 64-rune overlap).
func ChunkDocument(kind, title, rawText string, opts ChunkOptions) []store.KBChunk {
	cleaned := strings.ReplaceAll(strings.TrimSpace(rawText), "\r\n", "\n")
	if cleaned == "" {
		return []store.KBChunk{}
	}
	maxR, overlap := opts.normalized()
	k := strings.ToLower(strings.TrimSpace(kind))
	docTitle := strings.TrimSpace(title)

	var chunks []store.KBChunk
	switch k {
	case "faq":
		chunks = chunkFAQ(docTitle, cleaned)
	case "csv":
		chunks = chunkCSV(docTitle, cleaned, maxR, overlap)
	case "markdown":
		chunks = chunkMarkdown(docTitle, cleaned, maxR, overlap)
	default:
		chunks = chunkSliding(docTitle, "", cleaned, maxR, overlap)
	}

	if len(chunks) == 0 {
		chunks = []store.KBChunk{{
			Heading: docTitle,
			Content: cleaned,
		}}
	}
	for i := range chunks {
		chunks[i].Seq = i + 1
	}
	return chunks
}

func chunkFAQ(docTitle, text string) []store.KBChunk {
	lines := strings.Split(text, "\n")
	var (
		out      []store.KBChunk
		curQ     string
		curABuf  []string
		section  = docTitle
	)

	flush := func() {
		q := strings.TrimSpace(curQ)
		a := strings.TrimSpace(strings.Join(curABuf, "\n"))
		if q == "" && a == "" {
			return
		}
		content := a
		if q != "" && a != "" {
			content = "Q: " + q + "\nA: " + a
		} else if q != "" {
			content = q
		}
		out = append(out, store.KBChunk{
			Heading: section,
			FAQQ:    q,
			Content: content,
		})
		curQ = ""
		curABuf = nil
	}

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			if curQ != "" && len(curABuf) > 0 {
				flush()
			}
			continue
		}
		if strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ") {
			flush()
			section = strings.TrimSpace(strings.TrimLeft(line, "# "))
			continue
		}
		if q, ok := stripQuestionPrefix(line); ok {
			flush()
			curQ = q
			continue
		}
		if a, ok := stripAnswerPrefix(line); ok {
			curABuf = append(curABuf, a)
			continue
		}
		if curQ == "" {
			curQ = line
		} else {
			curABuf = append(curABuf, line)
		}
	}
	flush()
	return out
}

func stripQuestionPrefix(line string) (string, bool) {
	prefixes := []string{"Q:", "Q：", "q:", "q：", "问:", "问：", "问题:", "问题：", "### "}
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			return strings.TrimSpace(strings.TrimPrefix(line, p)), true
		}
	}
	return "", false
}

func stripAnswerPrefix(line string) (string, bool) {
	prefixes := []string{"A:", "A：", "a:", "a：", "答:", "答：", "答案:", "答案："}
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			return strings.TrimSpace(strings.TrimPrefix(line, p)), true
		}
	}
	return "", false
}

func chunkCSV(docTitle, text string, maxR, overlap int) []store.KBChunk {
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil || len(rows) == 0 {
		return chunkSliding(docTitle, "", text, maxR, overlap)
	}

	header := rows[0]
	qIdx, aIdx := -1, -1
	for i, col := range header {
		norm := strings.ToLower(strings.TrimSpace(col))
		if norm == "q" || norm == "question" || norm == "问" || norm == "问题" || norm == "标题" {
			qIdx = i
		}
		if norm == "a" || norm == "answer" || norm == "答" || norm == "答案" || norm == "内容" || norm == "回复" {
			aIdx = i
		}
	}

	if qIdx >= 0 && aIdx >= 0 && len(rows) > 1 {
		out := make([]store.KBChunk, 0, len(rows)-1)
		for _, row := range rows[1:] {
			q := ""
			if qIdx < len(row) {
				q = strings.TrimSpace(row[qIdx])
			}
			a := ""
			if aIdx < len(row) {
				a = strings.TrimSpace(row[aIdx])
			}
			if q == "" && a == "" {
				continue
			}
			content := a
			if q != "" && a != "" {
				content = "Q: " + q + "\nA: " + a
			} else if q != "" {
				content = q
			}
			out = append(out, store.KBChunk{
				Heading: docTitle,
				FAQQ:    q,
				Content: content,
			})
		}
		return out
	}

	var lines []string
	startRow := 0
	hasHeader := len(rows) > 1
	if hasHeader {
		startRow = 1
	}
	for _, row := range rows[startRow:] {
		var parts []string
		for i, cell := range row {
			val := strings.TrimSpace(cell)
			if val == "" {
				continue
			}
			if hasHeader && i < len(header) && strings.TrimSpace(header[i]) != "" {
				parts = append(parts, fmt.Sprintf("%s: %s", strings.TrimSpace(header[i]), val))
			} else {
				parts = append(parts, val)
			}
		}
		if len(parts) > 0 {
			lines = append(lines, strings.Join(parts, "；"))
		}
	}
	return chunkSliding(docTitle, "", strings.Join(lines, "\n"), maxR, overlap)
}

func chunkMarkdown(docTitle, text string, maxR, overlap int) []store.KBChunk {
	lines := strings.Split(text, "\n")
	var (
		out        []store.KBChunk
		curHeading = docTitle
		buf        []string
	)

	flush := func() {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if body == "" {
			return
		}
		out = append(out, chunkSliding(curHeading, "", body, maxR, overlap)...)
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level >= 1 && level <= 6 && (level == len(trimmed) || trimmed[level] == ' ') {
				flush()
				h := strings.TrimSpace(trimmed[level:])
				if h != "" {
					if docTitle != "" && h != docTitle {
						curHeading = docTitle + " / " + h
					} else {
						curHeading = h
					}
				}
				continue
			}
		}
		buf = append(buf, line)
	}
	flush()
	return out
}

func chunkSliding(heading, faqQ, text string, maxR, overlap int) []store.KBChunk {
	sentences := splitSentences(text)
	if len(sentences) == 0 {
		return nil
	}

	var (
		out    []store.KBChunk
		cur    []string
		curLen int
	)

	flush := func() {
		body := strings.TrimSpace(strings.Join(cur, ""))
		if body == "" {
			return
		}
		out = append(out, store.KBChunk{
			Heading: heading,
			FAQQ:    faqQ,
			Content: body,
		})
	}

	for _, sent := range sentences {
		sentRunes := []rune(sent)
		if len(sentRunes) > maxR {
			if curLen > 0 {
				flush()
				cur = nil
				curLen = 0
			}
			step := maxR - overlap
			if step <= 0 {
				step = maxR
			}
			for start := 0; start < len(sentRunes); start += step {
				end := start + maxR
				if end > len(sentRunes) {
					end = len(sentRunes)
				}
				part := strings.TrimSpace(string(sentRunes[start:end]))
				if part != "" {
					out = append(out, store.KBChunk{
						Heading: heading,
						FAQQ:    faqQ,
						Content: part,
					})
				}
				if end == len(sentRunes) {
					break
				}
			}
			continue
		}

		if curLen > 0 && curLen+len(sentRunes) > maxR {
			flush()
			// Retain tail overlap sentences
			var nextCur []string
			nextLen := 0
			for i := len(cur) - 1; i >= 0; i-- {
				rLen := len([]rune(cur[i]))
				if nextLen+rLen > overlap && len(nextCur) > 0 {
					break
				}
				nextCur = append([]string{cur[i]}, nextCur...)
				nextLen += rLen
			}
			cur = nextCur
			curLen = nextLen
		}
		cur = append(cur, sent)
		curLen += len(sentRunes)
	}
	if curLen > 0 {
		flush()
	}
	return out
}

func splitSentences(text string) []string {
	var (
		out []string
		buf strings.Builder
	)
	for _, r := range text {
		buf.WriteRune(r)
		switch r {
		case '。', '！', '？', '；', '.', '!', '?', '\n':
			s := buf.String()
			if strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
			buf.Reset()
		}
	}
	if rest := buf.String(); strings.TrimSpace(rest) != "" {
		out = append(out, rest)
	}
	return out
}
