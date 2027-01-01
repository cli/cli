package env

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMerge(t *testing.T) {
	t.Run("replaces existing keys and appends new keys without mutating base", func(t *testing.T) {
		base := []string{"PATH=/bin", "GH_ACCOUNT=alice"}
		got := Merge(base, []string{"GH_ACCOUNT=bob", "EXTRA=1", "MALFORMED"})
		assert.Equal(t, []string{"PATH=/bin", "GH_ACCOUNT=bob", "EXTRA=1"}, got)
		assert.Equal(t, []string{"PATH=/bin", "GH_ACCOUNT=alice"}, base)
	})

	t.Run("case-sensitive on Unix and case-insensitive on Windows", func(t *testing.T) {
		base := []string{"gh_account=alice"}
		assert.Equal(t, []string{"gh_account=alice", "GH_ACCOUNT=bob"}, merge(false, base, []string{"GH_ACCOUNT=bob"}))
		assert.Equal(t, []string{"GH_ACCOUNT=bob"}, merge(true, base, []string{"GH_ACCOUNT=bob"}))
	})

	t.Run("removes all duplicate matching keys before appending override", func(t *testing.T) {
		unixBase := []string{"FOO=1", "BAR=keep", "FOO=2", "foo=lower"}
		assert.Equal(t, []string{"BAR=keep", "foo=lower", "FOO=3"}, merge(false, unixBase, []string{"FOO=3"}))

		winBase := []string{"Gh_Account=first", "PATH=/bin", "GH_ACCOUNT=second", "gh_account=third"}
		assert.Equal(t, []string{"PATH=/bin", "GH_ACCOUNT=bob"}, merge(true, winBase, []string{"GH_ACCOUNT=bob"}))
	})

	t.Run("ignores empty-key overrides and preserves Windows hidden drive entries", func(t *testing.T) {
		base := []string{"=C:=C:\\work", "=D:=D:\\repo", "FOO=1"}
		got := merge(true, base, []string{"=C:=C:\\other", "=ignored", "FOO=2"})
		assert.Equal(t, []string{"=C:=C:\\work", "=D:=D:\\repo", "FOO=2"}, got)

		gotUnix := merge(false, base, []string{"=ignored", "FOO=2"})
		assert.Equal(t, []string{"=C:=C:\\work", "=D:=D:\\repo", "FOO=2"}, gotUnix)
	})
}
