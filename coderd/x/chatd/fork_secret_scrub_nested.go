package chatd

// This file is fork code: it finds the parts of tool output that show a
// secret answer, for scrubSecretAnswers.

import (
	"bytes"
	"cmp"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// secretDecodeMaxLayers is how many layers of JSON string escapes the scrub
// decodes.
const secretDecodeMaxLayers = 4

type textRange struct {
	start, end int
}

// secretSpan is a range of text that shows the answer with the given index.
type secretSpan struct {
	textRange
	answer int
}

// secretSearch collects the spans of text that show an answer. A search
// looks only at the ranges that no earlier search found.
type secretSearch struct {
	text  []byte
	open  []textRange
	next  []textRange
	spans []secretSpan
}

// findSecretSpans returns the spans of text that show an answer in one of
// its forms: each whole form in order, then each remaining prefix or suffix
// of a form of at least secretFragmentMinBytes. forms is indexed by answer.
// The time is linear in the text for each form.
func findSecretSpans(text []byte, forms [][][]byte) []secretSpan {
	search := secretSearch{text: text, open: []textRange{{start: 0, end: len(text)}}}
	for i := range forms {
		for _, form := range forms[i] {
			search.findForm(form, i)
		}
	}
	for i := range forms {
		for _, form := range forms[i] {
			search.findFragments(form, i)
		}
	}
	return mergeSecretSpans(search.spans)
}

func (s *secretSearch) findForm(form []byte, answer int) {
	s.find(answer, func(open textRange) (textRange, bool) {
		i := bytes.Index(s.text[open.start:open.end], form)
		start := open.start + i
		return textRange{start: start, end: start + len(form)}, i >= 0
	})
}

// findFragments finds each run of text that starts like form, and then each
// run that ends like it, for at least secretFragmentMinBytes.
func (s *secretSearch) findFragments(form []byte, answer int) {
	if len(form) < secretFragmentMinBytes {
		return
	}
	head := form[:secretFragmentMinBytes]
	s.find(answer, func(open textRange) (textRange, bool) {
		i := bytes.Index(s.text[open.start:open.end], head)
		if i < 0 {
			return textRange{}, false
		}
		start, n := open.start+i, len(head)
		for n < len(form) && start+n < open.end && s.text[start+n] == form[n] {
			n++
		}
		return textRange{start: start, end: start + n}, true
	})
	tail := form[len(form)-secretFragmentMinBytes:]
	s.find(answer, func(open textRange) (textRange, bool) {
		i := bytes.Index(s.text[open.start:open.end], tail)
		if i < 0 {
			return textRange{}, false
		}
		end, n := open.start+i+len(tail), len(tail)
		for n < len(form) && end-n > open.start && s.text[end-n-1] == form[len(form)-1-n] {
			n++
		}
		return textRange{start: end - n, end: end}, true
	})
}

// find takes each range that first returns out of the open ranges. first
// returns the first match in an open range.
func (s *secretSearch) find(answer int, first func(open textRange) (textRange, bool)) {
	s.next = s.next[:0]
	for _, open := range s.open {
		for open.start < open.end {
			match, ok := first(open)
			if !ok {
				break
			}
			s.spans = append(s.spans, secretSpan{textRange: match, answer: answer})
			if open.start < match.start {
				s.next = append(s.next, textRange{start: open.start, end: match.start})
			}
			open.start = match.end
		}
		if open.start < open.end {
			s.next = append(s.next, open)
		}
	}
	s.open, s.next = s.next, s.open
}

// mergeSecretSpans sorts spans and joins those that overlap. A joined span
// shows the answer with the lowest index, which has the longest value.
func mergeSecretSpans(spans []secretSpan) []secretSpan {
	slices.SortFunc(spans, func(a, b secretSpan) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end), cmp.Compare(a.answer, b.answer))
	})
	merged := spans[:0]
	for _, span := range spans {
		if len(merged) > 0 {
			if last := &merged[len(merged)-1]; span.start < last.end {
				last.end = max(last.end, span.end)
				last.answer = min(last.answer, span.answer)
				continue
			}
		}
		merged = append(merged, span)
	}
	return merged
}

// addNestedSecretSpans returns spans with the ranges of text that show a
// value after up to secretDecodeMaxLayers layers of JSON string escapes are
// decoded. values is indexed by answer.
func addNestedSecretSpans(text []byte, spans []secretSpan, values [][][]byte) []secretSpan {
	// A match in one layer can be a part of a longer match in the next, so
	// no layer is changed before all of them are searched.
	layer := newSecretTextLayer(text)
	found := spans
	for range secretDecodeMaxLayers {
		if !layer.decode() {
			break
		}
		found = append(found, layer.sourceSpans(layer.find(values))...)
	}
	found = mergeSecretSpans(found)

	// A replaced span can end inside an escape of a deeper layer, and the
	// text after it then decodes in another way. So search the layers of
	// the result too, each with the spans of the layers before it replaced.
	layer = newSecretTextLayer(text)
	layer.replace(found)
	for range secretDecodeMaxLayers {
		if !layer.decode() {
			break
		}
		layerSpans := layer.find(values)
		found = append(found, layer.sourceSpans(layerSpans)...)
		layer.replace(layerSpans)
	}
	return mergeSecretSpans(found)
}

// secretTextLayer is source text after some layers of JSON string escapes
// were decoded. starts[i] is the source offset of the unit that text[i]
// came from: one source byte, a whole escape or a replaced span. The bytes
// of one unit share their offset, and units follow each other without a
// gap, so a unit ends where the next one starts. starts has one more entry
// than text, the length of the source. A replaced span is one zero byte,
// which no value holds.
type secretTextLayer struct {
	text   []byte
	starts []int
}

func newSecretTextLayer(source []byte) *secretTextLayer {
	starts := make([]int, len(source)+1)
	for i := range starts {
		starts[i] = i
	}
	return &secretTextLayer{text: bytes.Clone(source), starts: starts}
}

// find returns the spans of the layer that show a value, grown to whole
// units.
func (l *secretTextLayer) find(values [][][]byte) []secretSpan {
	spans := findSecretSpans(l.text, values)
	for i := range spans {
		span := &spans[i]
		for span.start > 0 && l.starts[span.start-1] == l.starts[span.start] {
			span.start--
		}
		for span.end < len(l.text) && l.starts[span.end-1] == l.starts[span.end] {
			span.end++
		}
	}
	return mergeSecretSpans(spans)
}

// sourceSpans returns the source ranges of spans of whole units.
func (l *secretTextLayer) sourceSpans(spans []secretSpan) []secretSpan {
	source := slices.Clone(spans)
	for i := range source {
		source[i].start = l.starts[source[i].start]
		source[i].end = l.starts[source[i].end]
	}
	return source
}

// replace makes each of the merged spans one replaced unit.
func (l *secretTextLayer) replace(spans []secretSpan) {
	read, write := 0, 0
	for _, span := range spans {
		start := l.starts[span.start]
		copy(l.starts[write:], l.starts[read:span.start])
		write += copy(l.text[write:], l.text[read:span.start])
		l.text[write], l.starts[write] = 0, start
		write++
		read = span.end
	}
	l.moveTail(read, write)
}

// decode decodes one layer of JSON string escapes in place and reports
// whether there was one. An invalid escape and a lone surrogate stay.
func (l *secretTextLayer) decode() bool {
	decoded := false
	write := 0
	for read := 0; read < len(l.text); {
		start := l.starts[read]
		r, n := decodeJSONEscape(l.text[read:])
		if n == 0 {
			l.text[write], l.starts[write] = l.text[read], start
			read++
			write++
			continue
		}
		decoded = true
		read += n
		// The UTF-8 encoding is never longer than the escape.
		for range utf8.EncodeRune(l.text[write:], r) {
			l.starts[write] = start
			write++
		}
	}
	l.moveTail(len(l.text), write)
	return decoded
}

// moveTail moves the text from read on to write, where the layer then ends.
func (l *secretTextLayer) moveTail(read, write int) {
	copy(l.starts[write:], l.starts[read:])
	write += copy(l.text[write:], l.text[read:])
	l.text = l.text[:write]
	l.starts = l.starts[:write+1]
}

// decodeJSONEscape returns the character of the JSON string escape at the
// start of text and the length of the escape, or 0 if there is none.
func decodeJSONEscape(text []byte) (r rune, n int) {
	if len(text) < 2 || text[0] != '\\' {
		return 0, 0
	}
	switch text[1] {
	case '"', '\\', '/':
		return rune(text[1]), 2
	case 'b':
		return '\b', 2
	case 'f':
		return '\f', 2
	case 'n':
		return '\n', 2
	case 'r':
		return '\r', 2
	case 't':
		return '\t', 2
	}
	r, ok := decodeJSONUnicodeEscape(text)
	if !ok {
		return 0, 0
	}
	if !utf16.IsSurrogate(r) {
		return r, 6
	}
	low, ok := decodeJSONUnicodeEscape(text[6:])
	if !ok {
		return 0, 0
	}
	if r = utf16.DecodeRune(r, low); r == utf8.RuneError {
		return 0, 0
	}
	return r, 12
}

// decodeJSONUnicodeEscape returns the UTF-16 code unit of the \u escape at
// the start of text.
func decodeJSONUnicodeEscape(text []byte) (rune, bool) {
	if len(text) < 6 || text[0] != '\\' || text[1] != 'u' {
		return 0, false
	}
	var r rune
	for _, c := range text[2:6] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		case c >= 'A' && c <= 'F':
			c -= 'A' - 10
		default:
			return 0, false
		}
		r = r<<4 | rune(c)
	}
	return r, true
}

// replaceSecretSpans replaces each of the merged spans of text with the
// placeholder of its answer.
func replaceSecretSpans(text string, spans []secretSpan, answers []forkdb.ChatSecretAnswer) string {
	if len(spans) == 0 {
		return text
	}
	var out strings.Builder
	end := 0
	for _, span := range spans {
		_, _ = out.WriteString(text[end:span.start])
		_, _ = out.WriteString(secretPlaceholder(answers[span.answer].ToolCallID))
		end = span.end
	}
	_, _ = out.WriteString(text[end:])
	return out.String()
}
