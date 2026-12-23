//go:build linux

package main

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestFlyoutPosition(t *testing.T) {
	rect := func(x, y, w, h int) application.Rect { return application.Rect{X: x, Y: y, Width: w, Height: h} }
	screen := rect(0, 0, 1920, 1080)
	const w, h = 360, 500
	const midX, midY = 1920/2 - w/2, 1080/2 - h/2

	cases := []struct {
		name         string
		x, y         int
		screens      []screenArea
		wantX, wantY int
	}{
		{"top bar", midX, midY, []screenArea{{screen, rect(0, 27, 1920, 1053)}}, 1552, 35},
		{"bottom panel", midX, midY, []screenArea{{screen, rect(0, 0, 1920, 1040)}}, 1552, 532},
		{"top bar and a dock", midX, midY, []screenArea{{screen, rect(70, 27, 1850, 1053)}}, 1552, 35},
		{"panels unknown", midX, midY, []screenArea{{screen, screen}}, 1552, 40},
		{"no work area", midX, midY, []screenArea{{screen, rect(0, 0, 0, 0)}}, 1552, 40},
		{"second screen", 1920 + midX, midY, []screenArea{{screen, screen}, {rect(1920, 0, 1920, 1080), rect(1920, 27, 1920, 1053)}}, 3472, 35},
		{"icon in the top bar", 1500, 13, []screenArea{{screen, rect(0, 27, 1920, 1053)}}, 1500, 35},
		{"icon in the bottom panel", 1500, 560, []screenArea{{screen, rect(0, 0, 1920, 1040)}}, 1500, 532},
		{"icon in a top bar, panels unknown", 1500, 13, []screenArea{{screen, screen}}, 1500, 40},
		{"icon in a bottom panel, panels unknown", 1500, 560, []screenArea{{screen, screen}}, 1500, 540},
		{"beside the icon stays", 1500, 300, []screenArea{{screen, rect(0, 27, 1920, 1053)}}, 1500, 300},
		{"no screens", midX, midY, nil, midX, midY},
	}
	for _, c := range cases {
		if x, y := flyoutPosition(c.x, c.y, w, h, c.screens); x != c.wantX || y != c.wantY {
			t.Errorf("%s: got %d,%d, want %d,%d", c.name, x, y, c.wantX, c.wantY)
		}
	}
}

func TestClickIsMenuOpeningOnlyForMenus(t *testing.T) {
	if clickIsMenuOpening() {
		t.Error("a plain call was taken for the menu opening")
	}
}
