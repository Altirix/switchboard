package designreview_test

import (
	"image"
	"image/color"
	"reflect"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
)

var (
	paper = color.RGBA{0xff, 0xff, 0xff, 0xff}
	ink   = color.RGBA{0x10, 0x10, 0x10, 0xff}
	grass = color.RGBA{0x20, 0xa0, 0x40, 0xff}
)

// picture is a w by h picture of bg, with each of spots painted in ink.
func picture(w, h int, bg color.RGBA, spots ...image.Rectangle) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, bg)
			for _, s := range spots {
				if image.Pt(x, y).In(s) {
					img.SetRGBA(x, y, ink)
				}
			}
		}
	}
	return img
}

var diffSettings = designreview.DiffSettings{Cell: 6, Threshold: 40, Merge: 18, MinCells: 2}

func TestChangedFindsNothingInTheSamePicture(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper, image.Rect(20, 20, 30, 30))
	b := picture(60, 60, paper, image.Rect(20, 20, 30, 30))

	areas := designreview.Changed(a, b, diffSettings)

	if len(areas) != 0 {
		t.Fatalf("areas %v in two equal pictures", areas)
	}
}

func TestChangedGivesTheCellsAroundAChange(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper)
	b := picture(60, 60, paper, image.Rect(20, 20, 30, 30))

	areas := designreview.Changed(a, b, diffSettings)

	want := []image.Rectangle{image.Rect(18, 18, 30, 30)}
	if !reflect.DeepEqual(areas, want) {
		t.Fatalf("areas %v, want %v", areas, want)
	}
}

func TestChangedKeepsFarChangesApart(t *testing.T) {
	t.Parallel()
	a := picture(120, 60, paper)
	b := picture(120, 60, paper, image.Rect(0, 0, 12, 12), image.Rect(96, 36, 108, 48))

	areas := designreview.Changed(a, b, diffSettings)

	want := []image.Rectangle{image.Rect(0, 0, 12, 12), image.Rect(96, 36, 108, 48)}
	if !reflect.DeepEqual(areas, want) {
		t.Fatalf("areas %v, want %v", areas, want)
	}
}

func TestChangedJoinsChangesThatAreNear(t *testing.T) {
	t.Parallel()
	a := picture(120, 60, paper)
	b := picture(120, 60, paper, image.Rect(0, 0, 12, 12), image.Rect(24, 0, 36, 12))

	areas := designreview.Changed(a, b, diffSettings)

	want := []image.Rectangle{image.Rect(0, 0, 36, 12)}
	if !reflect.DeepEqual(areas, want) {
		t.Fatalf("areas %v, want %v", areas, want)
	}
}

func TestChangedDropsAreasUnderTheSmallestSize(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper)
	b := picture(60, 60, paper, image.Rect(31, 31, 32, 32))

	areas := designreview.Changed(a, b, diffSettings)

	if len(areas) != 0 {
		t.Fatalf("a one pixel change gave areas %v", areas)
	}
}

func TestChangedIgnoresColourShiftsUnderTheThreshold(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper)
	b := picture(60, 60, color.RGBA{0xe0, 0xe0, 0xe0, 0xff})

	areas := designreview.Changed(a, b, diffSettings)

	if len(areas) != 0 {
		t.Fatalf("a shift of 31 gave areas %v", areas)
	}
}

func TestChangedCountsWhatOnlyTheLargerPictureHas(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper)
	b := picture(60, 72, paper)

	areas := designreview.Changed(a, b, diffSettings)

	want := []image.Rectangle{image.Rect(0, 60, 60, 72)}
	if !reflect.DeepEqual(areas, want) {
		t.Fatalf("areas %v, want %v", areas, want)
	}
}

func TestChangedReadsPicturesThatDoNotStartAtZero(t *testing.T) {
	t.Parallel()
	a := picture(60, 60, paper)
	b := picture(80, 80, paper, image.Rect(0, 0, 20, 20)).SubImage(image.Rect(20, 20, 80, 80))

	areas := designreview.Changed(a, b, diffSettings)

	if len(areas) != 0 {
		t.Fatalf("areas %v in two equal pictures", areas)
	}
}
