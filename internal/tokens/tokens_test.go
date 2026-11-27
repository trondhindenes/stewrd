package tokens_test

import (
	"regexp"
	"testing"

	"stewrd/internal/tokens"
)

func TestGeneratedTokensParseBackToTheirKind(t *testing.T) {
	for _, k := range []tokens.Kind{tokens.Personal, tokens.Team, tokens.Org} {
		tok := tokens.Generate(k)
		got, err := tokens.Parse(tok)
		if err != nil || got != k {
			t.Fatalf("Parse(%q) = %v, %v; want %v", tok, got, err, k)
		}
	}
}

func TestTokensAreRecognisableBySecretScanners(t *testing.T) {
	// The documented pattern for secret-scanning custom patterns.
	re := regexp.MustCompile(`^` + tokens.Pattern + `$`)
	for i := 0; i < 50; i++ {
		if tok := tokens.Generate(tokens.Personal); !re.MatchString(tok) {
			t.Fatalf("%q doesn't match %s", tok, tokens.Pattern)
		}
	}
}

func TestTokensAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		tok := tokens.Generate(tokens.Org)
		if seen[tok] {
			t.Fatal("duplicate token")
		}
		seen[tok] = true
	}
}

func TestATypoIsCaughtByTheChecksum(t *testing.T) {
	tok := []byte(tokens.Generate(tokens.Personal))
	i := len(tok) - 10 // a character in the random part
	if tok[i] == 'a' {
		tok[i] = 'b'
	} else {
		tok[i] = 'a'
	}
	if _, err := tokens.Parse(string(tok)); err == nil {
		t.Fatal("altered token passed the checksum")
	}
}

func TestOtherStringsAreNotStewrdTokens(t *testing.T) {
	for _, s := range []string{"", "test-token", "stewrd_0123abcd", "stewrd_x_abc", "ghp_1234567890"} {
		if _, err := tokens.Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded", s)
		}
	}
}
