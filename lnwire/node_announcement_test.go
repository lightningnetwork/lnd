package lnwire

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNodeAliasValidation tests that the NewNodeAlias method will only accept
// valid node announcements.
func TestNodeAliasValidation(t *testing.T) {
	t.Parallel()

	var testCases = []struct {
		alias string
		valid bool
	}{
		// UTF-8 alias with valid length.
		{
			alias: "meruem",
			valid: true,
		},

		// UTF-8 alias with invalid length.
		{
			alias: "p3kysxqr23swl33m6h5grmzddgw5nsgkky3g52zc6frpwz",
			valid: false,
		},

		// String with non UTF-8 characters.
		{
			alias: "\xE0\x80\x80",
			valid: false,
		},
	}

	for _, testCase := range aliasTextCases() {
		testCases = append(testCases, struct {
			alias string
			valid bool
		}{alias: testCase.text, valid: testCase.validWrite})
	}
	for _, testCase := range testCases {
		_, err := NewNodeAlias(testCase.alias)
		if testCase.valid {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}

	// We don't author a zero-width joiner, but we accept one from others.
	_, err := NewNodeAlias("👨‍💻")
	require.ErrorContains(t, err, "disallowed Unicode character U+200D")
	zwj, err := ParseNodeAlias("👨‍💻")
	require.NoError(t, err)
	require.Equal(t, "👨‍💻", zwj.String())

	// Readers can preserve an unassigned code point in a received alias.
	const unassigned = "node \u0378"
	_, err = NewNodeAlias(unassigned)
	require.ErrorAs(t, err, new(*ErrInvalidNodeAlias))
	alias, err := ParseNodeAlias(unassigned)
	require.NoError(t, err)
	require.Equal(t, unassigned, alias.String())
}

// aliasTextCase distinguishes the writer rules from reader restrictions.
type aliasTextCase struct {
	name       string
	text       string
	validWrite bool
	validRead  bool
}

func aliasTextCases() []aliasTextCase {
	return []aliasTextCase{
		{name: "Cc control", text: "meruem\t", validRead: true},
		{name: "Cf format", text: "meruem\u200b", validRead: true},
		{name: "Co private use", text: "meruem\ue000", validRead: true},
		{
			name: "Zl line separator", text: "meruem\u2028",
			validRead: true,
		},
		{
			name: "Zp paragraph separator", text: "meruem\u2029",
			validRead: true,
		},
		{name: "leading NUL", text: "\x00abc"},
		{name: "trailing NUL", text: "abc\x00"},
		{name: "embedded NUL", text: "mer\x00uem"},
		{name: "malformed UTF-8", text: "meruem\xff"},
		{
			name: "Japanese", text: "ナンセンス 1杯",
			validWrite: true, validRead: true,
		},
		{
			name: "emoji", text: "node \U0001f369",
			validWrite: true, validRead: true,
		},
		{
			name: "combining mark", text: "cafe\u0301",
			validWrite: true, validRead: true,
		},
	}
}

// TestNodeAliasWirePadding verifies that only trailing NUL padding is ignored
// during validation and that the original 32 wire bytes are preserved.
func TestNodeAliasWirePadding(t *testing.T) {
	t.Parallel()

	var original NodeAlias
	copy(original[:], "meruem")

	var buf bytes.Buffer
	require.NoError(t, WriteElement(&buf, original))
	require.Equal(t, original[:], buf.Bytes())

	var decoded NodeAlias
	require.NoError(t, ReadElement(bytes.NewReader(buf.Bytes()), &decoded))
	require.Equal(t, original, decoded)

	var invalidAlias *ErrInvalidNodeAlias
	for _, text := range []string{"\x00abc", "mer\x00uem"} {
		var raw NodeAlias
		copy(raw[:], text)
		buf.Reset()
		err := WriteElement(&buf, raw)
		require.ErrorAs(t, err, &invalidAlias)

		err = ReadElement(bytes.NewReader(raw[:]), &decoded)
		require.ErrorAs(t, err, &invalidAlias)

		_, err = ParseNodeAlias(text)
		require.ErrorAs(t, err, &invalidAlias)
	}

	_, err := ParseNodeAlias("meruem\x00")
	require.ErrorAs(t, err, &invalidAlias)

	// The constructor sees the complete unpadded input, so a trailing NUL
	// supplied by a local caller is invalid too.
	_, err = NewNodeAlias("meruem\x00")
	require.ErrorAs(t, err, &invalidAlias)
}
