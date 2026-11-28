package main

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
)

// convert2BPPToPNG converts a 2BPP tile to a PNG image
func convert2BPPToPNG(height int, tile []byte, img *image.RGBA, xPos int, yPos int) {
	for i := 0; i < width*height; i += 8 * bitDepth {
		highBit := 0
		lowBit := 0
		colorVal := 0

		for x := 0; x < 8; x++ {
			for y := 0; y < 8; y++ {
				if i+2*y+1 >= len(tile) {
					break
				}

				// Given that bit depth is 2:
				highBit = int(tile[i+2*y+1]>>(7-x)) & 0x01
				lowBit = int(tile[i+2*y]>>(7-x)) & 0x01
				value := (highBit << 1) | lowBit
				colorVal = int(255 * (float32(3-value) / 3))

				var c color.Color = color.RGBA{R: uint8(colorVal), G: uint8(colorVal), B: uint8(colorVal), A: 255}

				img.Set(x+(xPos*8), y+(yPos*8), c)
			}
		}

		xPos++
		if xPos >= (width / 8) {
			xPos = 0
			yPos++
		}
	}
}

// saveToDisk writes img to outputFilename atomically: the PNG is encoded into
// a temporary file in the same directory and renamed into place, so a failure
// never leaves a half-written or empty PNG behind and no temporary files
// remain after the run.
func saveToDisk(outputFilename string, img image.Image) error {
	dir := filepath.Dir(outputFilename)

	tmp, err := os.CreateTemp(dir, ".gbgraphics-*.png")
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	tmpName := tmp.Name()

	if err := png.Encode(tmp, img); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("failed to encode image: %w", err)
	}

	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to write temporary file: %w", err)
	}

	// On Windows os.Rename cannot replace an existing file, so remove any
	// previous output first. This also makes reruns idempotent.
	if err := os.Remove(outputFilename); err != nil && !os.IsNotExist(err) {
		os.Remove(tmpName)
		return fmt.Errorf("failed to replace existing file: %w", err)
	}

	if err := os.Rename(tmpName, outputFilename); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to move file into place: %w", err)
	}

	return nil
}

// removeDuplicateByte removes duplicate byte slices, keeping the first
// occurrence of each distinct sequence.
func removeDuplicateByte(byteSlice [][]byte) [][]byte {
	allKeys := make(map[string]bool)

	var list [][]byte

	for _, item := range byteSlice {
		if _, value := allKeys[string(item)]; !value {
			allKeys[string(item)] = true

			list = append(list, item)
		}
	}

	return list
}

func compare(tile []byte, code []byte) bool {
	for i, b := range tile {
		if b != code[i] {
			return false
		}
	}

	return true
}

func areImagesEqual(img1, img2 image.Image) bool {
	bounds1 := img1.Bounds()
	bounds2 := img2.Bounds()

	if bounds1.Dx() != bounds2.Dx() || bounds1.Dy() != bounds2.Dy() {
		return false
	}

	for y := bounds1.Min.Y; y < bounds1.Max.Y; y++ {
		for x := bounds1.Min.X; x < bounds1.Max.X; x++ {
			if img1.At(x, y) != img2.At(x, y) {
				return false
			}
		}
	}

	return true
}

func flipImageHorizontally(img image.Image) image.Image {
	bounds := img.Bounds()
	flipped := image.NewRGBA(bounds)

	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			flipped.Set(bounds.Max.X-1-x, y, img.At(x, y))
		}
	}

	return flipped
}

func flipImageVertically(img image.Image) image.Image {
	bounds := img.Bounds()
	flipped := image.NewRGBA(bounds)

	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			flipped.Set(x, bounds.Max.Y-1-y, img.At(x, y))
		}
	}

	return flipped
}

func areImagesEquivalent(img1, img2 image.Image) bool {
	if areImagesEqual(img1, img2) {
		return true
	}

	flippedHorizontally := flipImageHorizontally(img1)
	if areImagesEqual(flippedHorizontally, img2) {
		return true
	}

	flippedVertically := flipImageVertically(img1)
	if areImagesEqual(flippedVertically, img2) {
		return true
	}

	flippedBoth := flipImageVertically(flippedHorizontally)
	return areImagesEqual(flippedBoth, img2)
}
