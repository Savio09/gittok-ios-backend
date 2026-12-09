package sandbox

// Board is a settled 2048 board in display order, with zero for empty cells.
type Board [4][4]int
type Direction string

const (
	Left  Direction = "ArrowLeft"
	Right Direction = "ArrowRight"
	Up    Direction = "ArrowUp"
	Down  Direction = "ArrowDown"
)

// ObservedMove evaluates independent samples around a single arrow input.
// The caller supplies the timing, provenance, and authentication of the samples.
func ObservedMove(control, before Board, key Direction, after, settled Board) bool {
	if before != control || after != settled {
		return false
	}
	expected, ok := before.slide(key)
	if !ok || before == expected {
		return false
	}
	spawns := 0
	for row := range expected {
		for col, want := range expected[row] {
			got := after[row][col]
			if got == want {
				continue
			}
			if want != 0 || (got != 2 && got != 4) {
				return false
			}
			spawns++
		}
	}
	return spawns == 1
}

func coordinate(d Direction, line, offset int) (row, col int) {
	switch d {
	case Left:
		return line, offset
	case Right:
		return line, 3 - offset
	case Up:
		return offset, line
	default:
		return 3 - offset, line
	}
}

func (b Board) slide(d Direction) (Board, bool) {
	if d != Left && d != Right && d != Up && d != Down {
		return Board{}, false
	}
	var result Board
	for line := range b {
		var tiles [4]int
		n := 0
		for offset := range tiles {
			row, col := coordinate(d, line, offset)
			v := b[row][col]
			if v == 0 {
				continue
			}
			if v < 2 || v > 1<<17 || v&(v-1) != 0 {
				return Board{}, false
			}
			tiles[n] = v
			n++
		}
		for i, out := 0, 0; i < n; out++ {
			v := tiles[i]
			i++
			if i < n && tiles[i] == v {
				v *= 2
				i++
			}
			row, col := coordinate(d, line, out)
			result[row][col] = v
		}
	}
	return result, true
}
