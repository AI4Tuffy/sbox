package media

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestInlineImageEstimate(t *testing.T) {
	for _, test := range []struct {
		w, h int
		mime string
		want int64
	}{{7, 9, "image/png", 256}, {1200, 750, "image/jpeg", 1200}, {2000, 2000, "image/png", 4096}} {
		img := image.NewGray(image.Rect(0, 0, test.w, test.h))
		var buf bytes.Buffer
		var err error
		if test.mime == "image/png" {
			err = png.Encode(&buf, img)
		} else {
			err = jpeg.Encode(&buf, img, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, e := ImageTokens(test.mime, base64.StdEncoding.EncodeToString(buf.Bytes()))
		if e != nil || got != test.want {
			t.Fatalf("%dx%d: %d, %v", test.w, test.h, got, e)
		}
	}
	if _, e := ImageTokens("image/png", "bogus"); e == nil {
		t.Fatal("invalid data was accepted")
	}
}
