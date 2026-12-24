package chatd

// This file is fork code: it tests that scrubSecretAnswers finds a value
// under several layers of JSON string escapes.

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// layeredValue has long parts that no encoder changes at both ends and
// in the middle, so a scrub that finds only the ends fails the tests.
const layeredValue = "first-part<middle&part>\"q\\r$\n\u00e4-final-part"

// jsonContentEncoders write a value as the content of a JSON string, as
// different JSON encoders do.
var jsonContentEncoders = []struct {
	name   string
	encode func(string) string
}{
	{"HTMLEscape", jsonStringContent},
	{"NoHTMLEscape", jsonStringContentNoHTMLEscape},
	{"UpperHex", func(s string) string { return upperJSONEscapes(jsonStringContent(s)) }},
	{"ASCII", func(s string) string { return jsonStringContentASCII(jsonStringContent(s), "\\u%04x") }},
	{"ASCIIUpperHex", func(s string) string {
		return jsonStringContentASCII(upperJSONEscapes(jsonStringContentNoHTMLEscape(s)), "\\u%04X")
	}},
}

func encodeLayers(text string, encode func(string) string, layers int) string {
	for range layers {
		text = encode(text)
	}
	return text
}

// decodeJSONLayer decodes one layer of JSON string escapes. It shares no
// code with the scrub.
func decodeJSONLayer(text string) string {
	unit := func(s string) (rune, bool) {
		if len(s) < 6 || s[:2] != `\u` {
			return 0, false
		}
		n, err := strconv.ParseUint(s[2:6], 16, 16)
		return rune(n), err == nil
	}
	short := strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\/`, "/", `\b`, "\b", `\f`, "\f", `\n`, "\n", `\r`, "\r", `\t`, "\t")
	var out strings.Builder
	for text != "" {
		n := 1
		piece := text[:1]
		if r, ok := unit(text); ok {
			if !utf16.IsSurrogate(r) {
				n, piece = 6, string(r)
			} else if low, ok := unit(text[6:]); ok && utf16.DecodeRune(r, low) != '\uFFFD' {
				n, piece = 12, string(utf16.DecodeRune(r, low))
			}
		} else if len(text) >= 2 && text[0] == '\\' {
			if decoded := short.Replace(text[:2]); decoded != text[:2] {
				n, piece = 2, decoded
			}
		}
		_, _ = out.WriteString(piece)
		text = text[n:]
	}
	return out.String()
}

// secretLayers returns scrubbed text and its decoded layers, with a zero
// byte for each placeholder, so a value that looks like a part of a
// placeholder does not match one.
func secretLayers(text string, answers []forkdb.ChatSecretAnswer) []string {
	for _, answer := range answers {
		text = strings.ReplaceAll(text, secretPlaceholder(answer.ToolCallID), "\x00")
	}
	layers := []string{text}
	for range secretDecodeMaxLayers {
		text = decodeJSONLayer(text)
		layers = append(layers, text)
	}
	return layers
}

// requireNoSecretRun fails if a layer of scrubbed text holds any run of
// secretFragmentMinBytes bytes of a value.
func requireNoSecretRun(t *testing.T, scrubbed string, answers []forkdb.ChatSecretAnswer) {
	t.Helper()
	for depth, layer := range secretLayers(scrubbed, answers) {
		for _, answer := range answers {
			for i := 0; i+secretFragmentMinBytes <= len(answer.Value); i++ {
				run := answer.Value[i : i+secretFragmentMinBytes]
				if strings.Contains(layer, run) {
					require.Failf(t, "a part of the value is left", "layer %d holds %q: %q", depth, run, scrubbed)
				}
			}
		}
	}
}

func TestScrubSecretAnswersNested(t *testing.T) {
	t.Parallel()

	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: layeredValue}}
	for _, encoder := range jsonContentEncoders {
		for layers := 1; layers <= secretDecodeMaxLayers; layers++ {
			t.Run(fmt.Sprintf("%s/%d", encoder.name, layers), func(t *testing.T) {
				t.Parallel()

				text := encodeLayers("x "+layeredValue+" y", encoder.encode, layers)
				decoded := text
				for range layers {
					var want string
					require.NoError(t, json.Unmarshal([]byte(`"`+decoded+`"`), &want))
					decoded = decodeJSONLayer(decoded)
					require.Equal(t, want, decoded, "the test decodes as encoding/json does")
				}
				require.Equal(t, "x "+layeredValue+" y", decoded)

				scrubbed := scrubSecretAnswers(text, answers)
				require.Equal(t, "x {{secret:call_s}} y", scrubbed)
				requireNoSecretRun(t, scrubbed, answers)
			})
		}
	}
}

func TestScrubSecretAnswersNestedCut(t *testing.T) {
	t.Parallel()

	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: layeredValue}}
	require.Equal(t, `x {{secret:call_s}}`, scrubSecretAnswers(`x first-part\\u003cmiddle\\u0026pa`, answers))
	require.Equal(t, `x {{secret:call_s}}`, scrubSecretAnswers(`x first-part\\\\u003cmiddle\\\\u0026pa`, answers))
	require.Equal(t, `{{secret:call_s}} y`, scrubSecretAnswers(`dle\\u0026part\\u003e\\\"q\\\\r$\\nä-final-part y`, answers))
	// A cut can also split an escape, and then the rest of it stays.
	require.Equal(t, `x {{secret:call_s}}\\u00`, scrubSecretAnswers(`x first-part\\u003cmiddle\\u00`, answers))

	for _, encoder := range jsonContentEncoders {
		for layers := 2; layers <= 3; layers++ {
			text := encodeLayers(layeredValue, encoder.encode, layers)
			for cut := range len(text) {
				requireNoSecretRun(t, scrubSecretAnswers(text[:cut], answers), answers)
				requireNoSecretRun(t, scrubSecretAnswers(text[cut:], answers), answers)
			}
		}
	}
}

func TestScrubSecretAnswersNestedTwoValues(t *testing.T) {
	t.Parallel()

	const inner = "inner-part\"&\\inner-end"
	answers := []forkdb.ChatSecretAnswer{
		{ToolCallID: "call_inner", Value: inner},
		{ToolCallID: "call_outer", Value: "outer-part<" + inner + ">\nouter-end"},
	}
	for layers := 1; layers <= secretDecodeMaxLayers; layers++ {
		text := encodeLayers("x "+answers[1].Value+" | "+inner+" y", jsonStringContent, layers)
		scrubbed := scrubSecretAnswers(text, answers)
		require.Equal(t, "x {{secret:call_outer}} | {{secret:call_inner}} y", scrubbed, "%d layers", layers)
		requireNoSecretRun(t, scrubbed, answers)
	}

	// The first value ends inside an escape of the second layer, so the
	// second value shows only after the first one is replaced.
	shifted := []forkdb.ChatSecretAnswer{{ToolCallID: "call_a", Value: `abcdefg\`}, {ToolCallID: "call_b", Value: "nopqr\u00e4s"}}
	require.Equal(t, "{{secret:call_a}}{{secret:call_b}}", scrubSecretAnswers(`abcdefg\\nopqr\\u00e4s`, shifted))
}

func TestScrubSecretAnswersNestedSurrogates(t *testing.T) {
	t.Parallel()

	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: "\U0001F511-key-part-\U0001F600-end"}}
	require.Equal(t, `x {{secret:call_s}} y`,
		scrubSecretAnswers(`x \\ud83d\\udd11-key-part-\\ud83d\\ude00-end y`, answers))
	require.Equal(t, `x {{secret:call_s}} y`,
		scrubSecretAnswers(`x \\\\uD83D\\\\uDD11-key-part-\\\\uD83D\\\\uDE00-end y`, answers))
	// A lone surrogate next to the value is no part of a pair.
	require.Equal(t, `x \\ud83d{{secret:call_s}}\\uDE00 y`,
		scrubSecretAnswers(`x \\ud83d\\ud83d\\udd11-key-part-\\ud83d\\ude00-end\\uDE00 y`, answers))
}

func TestScrubSecretAnswersNestedNoValue(t *testing.T) {
	t.Parallel()

	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: layeredValue}, {ToolCallID: "call_t", Value: "t<1>"}}
	for _, text := range []string{
		`\`, `\\`, `\\\`, `\u`, `\u00`, `\\u003`, `\x41 \q \' \u00zz \U0041`,
		`\ud83d \uDE00 \ud83d\u0041 \ude00\ud83d \ud83d\ud83d\ude00`,
		`{"a":"{\"b\":\"{\\\"c\\\":\\\"\\\\u003C\\\\n\\\\t\\\\/\\\"}\"}"}`,
		"\\u0000 \x00 \\\\u0000",
		`first-p \\u003cmiddle\\u0026part\\u003e`,
		strings.Repeat(`\\\"\u00e4\\u00E4\/`, 100),
	} {
		require.Equal(t, text, scrubSecretAnswers(text, answers))
	}
}

// The scrub of 1 MiB must not take much more than 4 times the time of
// 256 KiB, and no allocation for each byte. Quadratic work takes 16 times as
// long.
//
//nolint:paralleltest // It measures time and allocations.
func TestScrubSecretAnswersNestedLinear(t *testing.T) {
	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: layeredValue}, {ToolCallID: "call_b", Value: strings.Repeat(`\`, 64) + "end"}}
	const small, large = 256 << 10, 1 << 20
	for _, tc := range []struct{ name, unit string }{
		{"Backslashes", `\`},
		{"UnicodeEscapes", `\u00`},
		{"DecodedEscapes", `\\u003c`},
		{"Values", encodeLayers(layeredValue, jsonStringContent, 3) + " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.Repeat(tc.unit, large/len(tc.unit)+1)[:large]
			run := func(size int) func() {
				return func() { _ = scrubSecretAnswers(text[:size], answers) }
			}
			require.Less(t, testing.AllocsPerRun(1, run(large)), float64(large/16))

			// The fastest of several runs leaves out the load of the machine.
			fastest := func(best time.Duration, size int) time.Duration {
				start := time.Now()
				run(size)()
				return min(best, time.Since(start))
			}
			smallTime, largeTime := time.Hour, time.Hour
			for range 10 {
				smallTime, largeTime = fastest(smallTime, small), fastest(largeTime, large)
				if largeTime < 8*smallTime {
					return
				}
			}
			t.Fatalf("256 KiB took %s and 1 MiB took %s", smallTime, largeTime)
		})
	}
}

func FuzzScrubSecretAnswersNested(f *testing.F) {
	f.Add(layeredValue, "other<value>\"", "x ", " y", uint8(2), uint8(0))
	f.Add(layeredValue, "middle&part", `\`, `\u00`, uint8(4), uint8(2))
	f.Add("\U0001F511-key-\U0001F600", "", `\ud83d`, `\ude00`, uint8(3), uint8(4))
	f.Add(`abcdefg\`, "nopqr\u00e4s", `abcdefg\\nopqr\\u00e4s `, "", uint8(1), uint8(0))
	f.Add("aaaaaaaaaaaa", "aaaaaaaaa", "aaa", "aaaa", uint8(2), uint8(1))
	f.Add(`\\\\\\\\\\`, `\n\n\n\n\n`, `\`, `\\`, uint8(4), uint8(1))
	f.Add("0", "n", `\`, "\x000\x00", uint8(1), uint8(3))
	f.Fuzz(func(t *testing.T, value, other, before, after string, layers, encoder uint8) {
		if strings.Contains(value+other, "\x00") {
			t.Skip("the database stores no value with a zero byte")
		}
		answers := []forkdb.ChatSecretAnswer{{ToolCallID: "call_s", Value: value}, {ToolCallID: "call_o", Value: other}}
		encode := jsonContentEncoders[int(encoder)%len(jsonContentEncoders)].encode
		text := before + encodeLayers(value+" "+other, encode, int(layers)%(secretDecodeMaxLayers+1)) + after
		scrubbed := scrubSecretAnswers(text, answers)
		for depth, layer := range secretLayers(scrubbed, answers) {
			for _, answer := range answers {
				if answer.Value == "" {
					continue
				}
				require.NotContains(t, layer, answer.Value, "layer %d of %q", depth, scrubbed)
				if len(answer.Value) >= secretFragmentMinBytes {
					require.NotContains(t, layer, answer.Value[:secretFragmentMinBytes], "layer %d of %q", depth, scrubbed)
					require.NotContains(t, layer, answer.Value[len(answer.Value)-secretFragmentMinBytes:], "layer %d of %q", depth, scrubbed)
				}
			}
		}
	})
}
