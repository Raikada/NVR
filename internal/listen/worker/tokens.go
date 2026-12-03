package worker

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// notTheTokens is what a sentence about a wrong token list starts with.
const notTheTokens = "The speech model's token list is not the one this recorder expects: "

// parseTokens reads tokens.txt: one token per line, the base64 of its
// bytes, a space and its number. The numbers must run from 0 without a
// gap. The result holds each token's bytes at its number.
func parseTokens(data []byte) ([][]byte, error) {
	byID := map[int][]byte{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(text) == "" {
			continue
		}
		fields := strings.Fields(text)
		var coded, number string
		switch len(fields) {
		case 1:
			// A token of no bytes has nothing in front of its number.
			number = fields[0]
		case 2:
			coded, number = fields[0], fields[1]
		default:
			return nil, fmt.Errorf("%sline %d has %d parts, not a token and its number.", notTheTokens, line, len(fields)) //nolint:revive,staticcheck
		}
		id, err := strconv.Atoi(number)
		if err != nil || id < 0 {
			return nil, fmt.Errorf("%sline %d has no token number.", notTheTokens, line) //nolint:revive,staticcheck
		}
		raw, err := base64.StdEncoding.DecodeString(coded)
		if err != nil {
			return nil, fmt.Errorf("%sthe token on line %d is not base64.", notTheTokens, line) //nolint:revive,staticcheck
		}
		if _, twice := byID[id]; twice {
			return nil, fmt.Errorf("%stoken number %d is there twice.", notTheTokens, id) //nolint:revive,staticcheck
		}
		byID[id] = raw
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%sit could not be read (%v).", notTheTokens, err) //nolint:revive,staticcheck
	}
	// The first three are marks; a list with nothing after them has no
	// words.
	if len(byID) <= tokenEnd+1 {
		return nil, fmt.Errorf("%sit lists %d tokens.", notTheTokens, len(byID)) //nolint:revive,staticcheck
	}
	out := make([][]byte, len(byID))
	for i := range out {
		raw, ok := byID[i]
		if !ok {
			return nil, fmt.Errorf("%stoken number %d is missing.", notTheTokens, i) //nolint:revive,staticcheck
		}
		out[i] = raw
	}
	return out, nil
}

// detokenise turns token numbers into text: the tokens' bytes one after
// another, read as UTF-8, with "▁" (how the model writes the start of a
// word) as a space, and spaces tidied. Tokens 0, 1 and 2 are marks, not
// text, and a number the list does not have adds nothing.
func detokenise(tokens [][]byte, ids []int64) string {
	var raw []byte
	for _, id := range ids {
		if id <= tokenEnd || id >= int64(len(tokens)) {
			continue
		}
		raw = append(raw, tokens[id]...)
	}
	text := strings.ToValidUTF8(string(raw), string(unicode.ReplacementChar))
	text = strings.ReplaceAll(text, "▁", " ")
	return strings.Join(strings.Fields(text), " ")
}

// hasWords reports whether text holds a letter or a digit. Text
// without one is not something a person said.
func hasWords(text string) bool {
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
