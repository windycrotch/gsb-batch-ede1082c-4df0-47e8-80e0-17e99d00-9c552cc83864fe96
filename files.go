package main

import (
	"fmt"
	"image"
	_ "image/png"
	"os"
	"path/filepath"
)

// readImageFromFilePath loads a PNG screenshot from disk.
func readImageFromFilePath(path string) (image.Image, error) {
	infile, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open screenshot: %w", err)
	}
	defer infile.Close()

	imData, imType, err := image.Decode(infile)
	if err != nil {
		return nil, fmt.Errorf("cannot decode screenshot: %w", err)
	}

	if imType != "png" {
		return nil, fmt.Errorf("screenshot must be a PNG file, got %s", imType)
	}

	return imData, nil
}

// validateScreenshot makes sure the screenshot has the exact Game Boy screen
// resolution and a color model the tile converter can work with.
func validateScreenshot(img image.Image) error {
	bounds := img.Bounds()
	if bounds.Dx() != gbScreenXRes || bounds.Dy() != gbScreenYRes {
		return fmt.Errorf("screenshot must be %dx%d pixels, got %dx%d", gbScreenXRes, gbScreenYRes, bounds.Dx(), bounds.Dy())
	}

	if err := checkColor(img); err != nil {
		return fmt.Errorf("screenshot has an unsupported color model: %w", err)
	}

	return nil
}

// ensureWritableDir verifies that the directory of outputFilename can be
// written to, before any real output is produced.
func ensureWritableDir(outputFilename string) error {
	dir := filepath.Dir(outputFilename)

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("output directory is not accessible: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("output path %q is not a directory", dir)
	}

	probe, err := os.CreateTemp(dir, ".gbgraphics-probe-*")
	if err != nil {
		return fmt.Errorf("output directory is not writable: %w", err)
	}
	probeName := probe.Name()
	if err := probe.Close(); err != nil {
		os.Remove(probeName)
		return fmt.Errorf("output directory is not writable: %w", err)
	}
	if err := os.Remove(probeName); err != nil {
		return fmt.Errorf("output directory is not writable: %w", err)
	}

	return nil
}

// removeDuplicateTiles keeps only the first tile of every pixel-equivalence
// class, where two tiles are equivalent if they are equal up to horizontal
// and/or vertical flipping.
func removeDuplicateTiles(tiles []image.Image) []image.Image {
	uniqueTiles := []image.Image{}

	for _, tile := range tiles {
		isUnique := true
		for j := 0; j < len(uniqueTiles); j++ {
			if areImagesEquivalent(tile, uniqueTiles[j]) {
				isUnique = false
				break
			}
		}

		if isUnique {
			uniqueTiles = append(uniqueTiles, tile)
		}
	}

	return uniqueTiles
}
