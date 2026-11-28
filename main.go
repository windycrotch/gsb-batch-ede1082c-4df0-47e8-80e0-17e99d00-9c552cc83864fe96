package main

import (
	"fmt"
	"os"
	"runtime/debug"

	"github.com/alexflint/go-arg"
)

var Commit = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}

	return ""
}()

type args struct {
	Rom        string `arg:"positional,required" help:"Path to the ROM file"`
	Screenshot string `arg:"required,--img" help:"path of in-game screenshot" placeholder:"<SCREENSHOT>"`
	Output     string `arg:"--output" help:"output file" default:"out.png" placeholder:"<FILE>"`
}

func (args) Description() string {
	return "GBGraphics - extract graphics from Gameboy ROM using a screenshot"
}

func (args) Version() string {
	return "Version (git commit):" + Commit
}

// scanResult holds the ROM addresses found by one horizontal-offset scan.
type scanResult struct {
	addresses []int
	err       error
}

func main() {
	var userInput args

	arg.MustParse(&userInput)

	if err := run(userInput); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(userInput args) error {
	if userInput.Rom == "" {
		return fmt.Errorf("no ROM specified")
	}

	romBytes, err := os.ReadFile(userInput.Rom)
	if err != nil {
		return fmt.Errorf("cannot read ROM file: %w", err)
	}

	// A ROM must hold at least one full 2BPP tile (16 bytes) to be searchable.
	if len(romBytes) < rangeLength {
		return fmt.Errorf("ROM file is empty or too short: %d bytes (need at least %d bytes for one tile)", len(romBytes), rangeLength)
	}

	// Load and validate the screenshot once; every offset scan reuses it.
	img, err := readImageFromFilePath(userInput.Screenshot)
	if err != nil {
		return err
	}

	if err := validateScreenshot(img); err != nil {
		return err
	}

	// Fail fast (before writing anything) if the output directory is not writable.
	if err := ensureWritableDir(userInput.Output); err != nil {
		return err
	}

	// Scan every horizontal offset (0-7 pixels). The scans run in parallel,
	// but each writes only its own slot, so the merged result below is
	// byte-for-byte identical to a serial run in offset order.
	results := make([]scanResult, 8)
	done := make(chan int, 8)
	for offset := 0; offset < 8; offset++ {
		go func(offset int) {
			addresses, err := scanOffset(img, romBytes, offset)
			results[offset] = scanResult{addresses: addresses, err: err}
			done <- offset
		}(offset)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	for _, res := range results {
		if res.err != nil {
			return res.err
		}
	}

	// Merge by ROM byte offset, in scan order (offset 0 first). Each ROM
	// offset yields exactly one output file, no matter how many screenshot
	// tiles or scan offsets found it.
	seen := make(map[int]bool)
	var addresses []int
	for _, res := range results {
		for _, address := range res.addresses {
			if !seen[address] {
				seen[address] = true
				addresses = append(addresses, address)
			}
		}
	}

	for _, address := range addresses {
		if err := processTile(address, userInput.Output, romBytes); err != nil {
			return err
		}
	}

	return nil
}
