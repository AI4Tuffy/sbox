package media

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"strings"
)

const MaxImage = 10 << 20

var ErrImage = errors.New("expected PNG, JPEG or WebP with valid dimensions in its first 4 KiB")

func Dimensions(header []byte) (mime string, w, h int, err error) {
	mime = http.DetectContentType(header)
	switch mime {
	case "image/png", "image/jpeg":
		cfg, _, e := image.DecodeConfig(bytes.NewReader(header))
		if e != nil {
			return "", 0, 0, ErrImage
		}
		w, h = cfg.Width, cfg.Height
	case "image/webp":
		if len(header) < 30 {
			return "", 0, 0, ErrImage
		}
		switch string(header[12:16]) {
		case "VP8X":
			w = 1 + int(header[24]) + int(header[25])<<8 + int(header[26])<<16
			h = 1 + int(header[27]) + int(header[28])<<8 + int(header[29])<<16
		case "VP8 ":
			if !bytes.Equal(header[23:26], []byte{0x9d, 1, 0x2a}) {
				return "", 0, 0, ErrImage
			}
			w = int(binary.LittleEndian.Uint16(header[26:])) & 0x3fff
			h = int(binary.LittleEndian.Uint16(header[28:])) & 0x3fff
		case "VP8L":
			if header[20] != 0x2f {
				return "", 0, 0, ErrImage
			}
			v := binary.LittleEndian.Uint32(header[21:])
			w = int(v&0x3fff) + 1
			h = int(v>>14&0x3fff) + 1
		default:
			return "", 0, 0, ErrImage
		}
	default:
		return "", 0, 0, ErrImage
	}
	if w <= 0 || h <= 0 {
		return "", 0, 0, ErrImage
	}
	return mime, w, h, nil
}
func ImageTokens(mime, encoded string) (int64, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(MaxImage) || len(encoded) == 0 {
		return 0, ErrImage
	}
	header, err := io.ReadAll(io.LimitReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)), 4096))
	if err != nil {
		return 0, ErrImage
	}
	actual, w, h, err := Dimensions(header)
	if err != nil || actual != mime {
		return 0, ErrImage
	}
	return int64(max(256, min(4096, math.Ceil(float64(w)*float64(h)/750)))), nil
}
