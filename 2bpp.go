package main

import (
	"fmt"
	"image"
	"image/color"
	"math"
)

// pngTo2BPP takes an 8x8 RGBA image and converts it to 2BPP, returning the
// original byte array (what the GB ROM would contain, and what you could see
// with a hex editor).
func pngTo2BPP(imData image.Image) ([]byte, error) {
	// Make sure it is 8x8
	if imData.Bounds().Dx() != 8 || imData.Bounds().Dy() != 8 {
		return nil, fmt.Errorf("tile must be 8x8 pixels, got %dx%d", imData.Bounds().Dx(), imData.Bounds().Dy())
	}

	if err := checkColor(imData); err != nil {
		return nil, err
	}

	var binCode []byte

	for y := 0; y < imData.Bounds().Max.Y; y++ {
		var binLow, binHigh uint8

		for x := 0; x < imData.Bounds().Max.X; x++ {
			var lowBit, highBit uint8

			pixelColor := imData.At(x, y)

			col, ok := pixelColor.(color.RGBA)
			if !ok {
				return nil, fmt.Errorf("unexpected pixel color type %T", pixelColor)
			}

			r := col.R
			g := col.G
			b := col.B

			if r == g && g == b {
				switch r {
				case 0: // black, r = 3
					highBit = 1
					lowBit = 1
				case 85: // dark gray, r = 2
					highBit = 1
					lowBit = 0
				case 170: // light gray, r = 1
					highBit = 0
					lowBit = 1
				case 255: // white, r = 0
					highBit = 0
					lowBit = 0
				default:
					return nil, fmt.Errorf("unknown gray level %d at pixel (%d,%d): screenshot must use the DMG palette", r, x, y)
				}
			} else {
				// Find the closest palette colour
				if red, green, blue := GetPaletteColour(darkest, PaletteBGB); r == red && g == green && b == blue {
					highBit = 1
					lowBit = 1
				} else if red, green, blue := GetPaletteColour(dark, PaletteBGB); r == red && g == green && b == blue {
					highBit = 1
					lowBit = 0
				} else if red, green, blue := GetPaletteColour(light, PaletteBGB); r == red && g == green && b == blue {
					highBit = 0
					lowBit = 1
				} else if red, green, blue := GetPaletteColour(lightest, PaletteBGB); r == red && g == green && b == blue {
					highBit = 0
					lowBit = 0
				} else {
					return nil, fmt.Errorf("unknown colour (%d,%d,%d) at pixel (%d,%d): screenshot must use the DMG palette", r, g, b, x, y)
				}
			}

			binLow += lowBit * uint8(math.Pow(2, float64(7-x)))
			binHigh += highBit * uint8(math.Pow(2, float64(7-x)))
		}

		binCode = append(binCode, binLow, binHigh)
	}

	return binCode, nil
}
