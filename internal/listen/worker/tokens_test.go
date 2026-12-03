package worker

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// tokenFile writes a token list the way tokens.txt holds it.
func tokenFile(words ...string) []byte {
	var b strings.Builder
	for i, w := range words {
		fmt.Fprintf(&b, "%s %d\n", base64.StdEncoding.EncodeToString([]byte(w)), i)
	}
	return []byte(b.String())
}

func TestParseTokens(t *testing.T) {
	got, err := parseTokens(tokenFile("<unk>", "<s>", "</s>", "▁hello", "▁there", "!"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 || string(got[3]) != "▁hello" || string(got[5]) != "!" {
		t.Fatalf("parsed %q", got)
	}

	// Any order, Windows line ends, blank lines and a token of no bytes.
	data := "PHM+ 1\r\nPHVuaz4= 0\r\n\r\nPC9zPg== 2\n 3\n4paBaGk= 4\n"
	got, err = parseTokens([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || string(got[0]) != "<unk>" || string(got[1]) != "<s>" || len(got[3]) != 0 || string(got[4]) != "▁hi" {
		t.Fatalf("parsed %q", got)
	}
}

func TestParseTokensRefuses(t *testing.T) {
	good := string(tokenFile("<unk>", "<s>", "</s>", "▁hello"))
	cases := []struct{ name, data, want string }{
		{"bad base64", good + "not*base64 4\n", "the token on line 5 is not base64."},
		{"missing id", good + "4paBaGk=\n", "line 5 has no token number."},
		{"id that is not a number", good + "4paBaGk= four\n", "line 5 has no token number."},
		{"a negative id", good + "4paBaGk= -1\n", "line 5 has no token number."},
		{"too many parts", good + "4paBaGk= 4 5\n", "line 5 has 3 parts, not a token and its number."},
		{"gap in ids", good + "4paBaGk= 5\n", "token number 4 is missing."},
		{"an id twice", good + "4paBaGk= 3\n", "token number 3 is there twice."},
		{"empty", "", "it lists 0 tokens."},
		{"only the marks", string(tokenFile("<unk>", "<s>", "</s>")), "it lists 3 tokens."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseTokens([]byte(c.data))
			wantSentence(t, err, notTheTokens, c.want)
		})
	}
}

func TestDetokenise(t *testing.T) {
	// "é" is two bytes; here they are split over two tokens, as a
	// byte-level token list may do.
	e := []byte("é")
	tokens := [][]byte{
		[]byte("<unk>"), []byte("<s>"), []byte("</s>"),
		[]byte("▁I"), []byte("▁have"), []byte("▁a"), []byte("▁parcel"), []byte("▁for"),
		[]byte("▁Ren"), e[:1], e[1:], []byte("."), []byte("▁"), {0xff},
	}
	cases := []struct {
		name string
		ids  []int64
		want string
	}{
		{"words", []int64{3, 4, 5, 6}, "I have a parcel"},
		{"a character split over two tokens", []int64{3, 4, 5, 6, 7, 8, 9, 10, 11}, "I have a parcel for René."},
		{"the marks never show", []int64{1, 3, 0, 4, 2}, "I have"},
		{"numbers the list does not have", []int64{3, 99, -4, 4}, "I have"},
		{"spaces are tidied", []int64{12, 12, 3, 12, 12, 4, 12}, "I have"},
		{"bytes that are not text", []int64{3, 13, 4}, "I� have"},
		{"half a character", []int64{3, 9}, "I�"},
		{"nothing", nil, ""},
	}
	for _, c := range cases {
		if got := detokenise(tokens, c.ids); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHasWords(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, "  ": false, "...": false, "?!": false, "�": false,
		"ok": true, "5": true, "é": true, "- yes.": true,
	} {
		if got := hasWords(text); got != want {
			t.Errorf("hasWords(%q) = %v", text, got)
		}
	}
}
