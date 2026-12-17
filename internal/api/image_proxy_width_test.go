package api

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestImgWidthBucket(t *testing.T) {
	cases := map[string]int{"": 0, "x": 0, "-5": 0, "1": 160, "160": 160, "161": 240, "300": 360, "1280": 1280, "1281": 0, "5000": 0}
	for in, want := range cases {
		if got := imgWidthBucket(in); got != want {
			t.Errorf("imgWidthBucket(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestImgEncodeWidthCap(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 1000, 1500))
	for i := range src.Pix {
		src.Pix[i] = byte(i)
	}
	src.Set(0, 0, color.NRGBA{255, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, src); err != nil {
		t.Fatal(err)
	}
	full, _, _, _, _, err := imgEncode(b.Bytes(), "image/png", 0)
	if err != nil {
		t.Fatal(err)
	}
	sized, _, _, _, _, err := imgEncode(b.Bytes(), "image/png", 360)
	if err != nil {
		t.Fatal(err)
	}
	cf, _, err := image.DecodeConfig(bytes.NewReader(full))
	if err != nil || cf.Width != 1000 {
		t.Fatalf("full = %+v %v, want 1000 wide", cf, err)
	}
	cs, _, err := image.DecodeConfig(bytes.NewReader(sized))
	if err != nil || cs.Width != 360 || cs.Height != 540 {
		t.Fatalf("sized = %+v %v, want 360x540", cs, err)
	}
	// From the cached full WebP: scaled again, not passed through.
	again, _, _, _, _, err := imgEncode(full, "", 360)
	if err != nil {
		t.Fatal(err)
	}
	if ca, _, _ := image.DecodeConfig(bytes.NewReader(again)); ca.Width != 360 {
		t.Errorf("from full webp = %d wide, want 360", ca.Width)
	}
	// Cache keys: the full size keeps the key from before sizes existed.
	if imgCacheFileW("u", 0) != imgCacheFile("u") || imgCacheFileW("u", 360) == imgCacheFile("u") {
		t.Error("cache keys: w=0 must match the old key, sized ones must differ")
	}
}
