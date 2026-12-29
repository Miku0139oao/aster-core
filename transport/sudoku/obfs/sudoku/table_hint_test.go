package sudoku

import "testing"

func TestTableHintIgnoresCustomPatternSpacing(t *testing.T) {
	for _, mode := range []string{"prefer_entropy", "up_ascii_down_entropy", "up_entropy_down_ascii"} {
		compact, err := NewTableWithCustom("hint-seed", mode, "xpxvvpvv")
		if err != nil {
			t.Fatalf("%s compact: %v", mode, err)
		}
		spaced, err := NewTableWithCustom("hint-seed", mode, " XpXv vPvv ")
		if err != nil {
			t.Fatalf("%s spaced: %v", mode, err)
		}
		if compact.Hint() != spaced.Hint() {
			t.Fatalf("%s: equivalent patterns got hints %d and %d", mode, compact.Hint(), spaced.Hint())
		}
		if compact.EncodeTable[0][0] != spaced.EncodeTable[0][0] {
			t.Fatalf("%s: equivalent patterns built different layouts", mode)
		}
		if got, want := compact.OppositeDirection().Hint(), spaced.OppositeDirection().Hint(); got != want {
			t.Fatalf("%s: opposite direction hints differ: %d vs %d", mode, got, want)
		}
	}
}
