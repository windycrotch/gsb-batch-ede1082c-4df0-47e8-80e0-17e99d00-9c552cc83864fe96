package main

import (
	"fmt"
	"image"
	"image/color"
	"strings"
)

// scanOffset cuts the screenshot into 8x8 tiles starting at the given
// horizontal pixel offset, deduplicates them by pixel equivalence (including
// horizontal and vertical flips), converts them to 2BPP byte sequences and
// locates those sequences in the ROM. It returns the ROM byte offsets in
// deterministic (first-seen) order.
func scanOffset(img image.Image, romBytes []byte, xOffset int) ([]int, error) {
	tiles := cutTiles(img, xOffset)

	uniqueTiles := removeDuplicateTiles(tiles)

	codes, err := tilesTo2BPP(uniqueTiles)
	if err != nil {
		return nil, err
	}

	uniqCodes := removeDuplicateByte(codes)

	return findTileAddresses(uniqCodes, romBytes), nil
}

// cutTiles splits the image into 8x8 tiles. The tile grid starts xOffset
// pixels from the left edge; the incomplete rightmost column of pixels is
// discarded. Tiles are returned in row-major order.
func cutTiles(img image.Image, xOffset int) []image.Image {
	bounds := img.Bounds()
	var tiles []image.Image

	for y := bounds.Min.Y; y+8 <= bounds.Max.Y; y += 8 {
		for x := bounds.Min.X + xOffset; x+8 <= bounds.Max.X; x += 8 {
			tile := image.NewRGBA(image.Rect(0, 0, 8, 8))

			for i := 0; i < 8; i++ {
				for j := 0; j < 8; j++ {
					tile.Set(i, j, img.At(x+i, y+j))
				}
			}

			tiles = append(tiles, tile)
		}
	}

	return tiles
}

// tilesTo2BPP converts every unique tile to its 2BPP byte sequence. Because
// tiles were deduplicated up to flips, the flipped orientations of each tile
// are converted as well, so a tile stored flipped in the ROM is still found.
// Orientations are emitted in a fixed order (original, horizontal flip,
// vertical flip, both flips) to keep the result deterministic.
func tilesTo2BPP(tiles []image.Image) ([][]byte, error) {
	codes := make([][]byte, 0, len(tiles))

	for _, tile := range tiles {
		orientations := []image.Image{
			tile,
			flipImageHorizontally(tile),
			flipImageVertically(tile),
			flipImageVertically(flipImageHorizontally(tile)),
		}

		for _, orientation := range orientations {
			code, err := pngTo2BPP(orientation)
			if err != nil {
				return nil, err
			}

			codes = append(codes, code)
		}
	}

	return codes, nil
}

// findTileAddresses returns the ROM byte offset of the first occurrence of
// each tile byte sequence. Offsets are returned in the order of uniqCodeTiles;
// each sequence contributes at most one offset, and matches never read past
// the end of the ROM.
func findTileAddresses(uniqCodeTiles [][]byte, romBytes []byte) []int {
	var addr []int

	for _, tile := range uniqCodeTiles {
		if len(tile) == 0 || len(tile) > len(romBytes) {
			continue
		}

		// Last valid start position: len(romBytes)-len(tile), inclusive.
		for j := 0; j+len(tile) <= len(romBytes); j++ {
			if compare(tile, romBytes[j:j+len(tile)]) {
				addr = append(addr, j)
				break
			}
		}
	}

	return addr
}

// processTile exports the 16-byte 2BPP tile found at the given ROM offset as
// a PNG file. The file name is derived from the output prefix and the ROM
// offset, so each ROM offset maps to exactly one file and distinct offsets
// never share a file name.
func processTile(offset int, outputFilename string, romBytes []byte) error {
	if offset < 0 || offset+rangeLength > len(romBytes) {
		return fmt.Errorf("tile offset 0x%X out of range for ROM of %d bytes", offset, len(romBytes))
	}

	tile := romBytes[offset : offset+rangeLength]

	img := image.NewRGBA(image.Rect(0, 0, width, width))
	for x := 0; x < width; x++ {
		for y := 0; y < width; y++ {
			img.Set(x, y, color.White)
		}
	}

	convert2BPPToPNG(width, tile, img, 0, 0)

	outputPrefix := strings.TrimSuffix(outputFilename, ".png")
	newOutputFilename := fmt.Sprintf("%s_0x%X.png", outputPrefix, offset)

	if err := saveToDisk(newOutputFilename, img); err != nil {
		return err
	}

	fmt.Printf("'% X' (Found at location 0x%X) converted to '%s'\n", tile, offset, newOutputFilename)

	return nil
}
