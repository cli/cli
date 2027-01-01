package featureflags_test

import (
	"testing"

	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/stretchr/testify/assert"
)

func TestSnapshot(t *testing.T) {
	t.Run("zero value disables all flags", func(t *testing.T) {
		var s featureflags.Snapshot
		assert.False(t, s.Enabled("any_flag"))
		assert.False(t, s.Enabled(""))
	})

	t.Run("returns configured values and disables unknown flags", func(t *testing.T) {
		s := featureflags.NewSnapshot(map[string]bool{
			"enabled_flag":  true,
			"disabled_flag": false,
		})
		assert.True(t, s.Enabled("enabled_flag"))
		assert.False(t, s.Enabled("disabled_flag"))
		assert.False(t, s.Enabled("unknown_flag"))
	})

	t.Run("copies input map so caller mutations do not affect snapshot", func(t *testing.T) {
		source := map[string]bool{"flag_a": true}
		s := featureflags.NewSnapshot(source)
		source["flag_a"] = false
		source["flag_b"] = true

		assert.True(t, s.Enabled("flag_a"))
		assert.False(t, s.Enabled("flag_b"))
	})
}
