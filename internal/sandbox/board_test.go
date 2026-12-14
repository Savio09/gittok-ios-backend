package sandbox

import "testing"

func Test2048MoveAndSpawn(t *testing.T) {
	before := Board{{2, 2, 2, 2}, {4, 0, 4, 0}}
	settled := Board{{4, 4, 0, 0}, {8, 0, 0, 0}}
	after := settled
	after[3][2] = 2
	if !ObservedMove(before, before, Left, after, after) {
		t.Fatal("valid single move rejected")
	}
	for name, modify := range map[string]func(*Board){
		"missing spawn":   func(b *Board) { b[3][2] = 0 },
		"unexpected tile": func(b *Board) { b[3][2] = 8 },
		"double spawn":    func(b *Board) { b[2][0] = 4 },
		"chain merge":     func(b *Board) { b[0] = [4]int{8, 0, 0, 0} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := after
			modify(&bad)
			if ObservedMove(before, before, Left, bad, bad) {
				t.Fatal("invalid observation accepted")
			}
		})
	}
	if ObservedMove(before, after, Left, after, after) || ObservedMove(before, before, Left, settled, after) || ObservedMove(before, before, Left, before, before) {
		t.Fatal("unstable or ignored input accepted")
	}
	if ObservedMove(before, before, Direction("reload"), after, after) {
		t.Fatal("unsupported action accepted")
	}
	if ObservedMove(Board{}, Board{}, Left, Board{{2}}, Board{{2}}) {
		t.Fatal("illegal move followed by animation")
	}
}

func Test2048Directions(t *testing.T) {
	for _, v := range []struct {
		d          Direction
		start, end Board
	}{
		{Right, Board{{2, 2}}, Board{{2, 0, 0, 4}}},
		{Left, Board{{0, 0, 2, 2}}, Board{{4, 0, 0, 2}}},
		{Down, Board{{2}, {2}}, Board{{2}, {}, {}, {4}}},
		{Up, Board{{}, {}, {2}, {2}}, Board{{4}, {}, {}, {2}}},
	} {
		if !ObservedMove(v.start, v.start, v.d, v.end, v.end) {
			t.Fatalf("%s rejected", v.d)
		}
	}
}
