// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"zikichombo.org/sound"
	"zikichombo.org/sound/sample"
)

func FormFormat(v sound.Form, codec sample.Codec) *Format {
	return NewFormat(v.Channels(), v.SampleRate(), codec)
}

// ErrSaveInProgress is returned by Save when another Save in this
// process is already writing to the same destination path.  Concurrent
// saves to one path do not interleave; the loser of the race gets this
// explicit error.
var ErrSaveInProgress = errors.New("wav: save already in progress for path")

var saveMu sync.Mutex
var saving = make(map[string]bool)

// Save encodes src as a 32 bit float wav file at path.
//
// Save is atomic with respect to path: the data is written to a
// temporary file in the same directory and only renamed into place
// once the complete file, including its final headers, has been
// written successfully.  If any step fails, path is never left
// holding a partially written wav file, and a later Save to the same
// path produces a file whose lengths match the frames actually
// written.
func Save(src sound.Source, path string) error {
	key, err := filepath.Abs(path)
	if err != nil {
		key = path
	}
	saveMu.Lock()
	if saving[key] {
		saveMu.Unlock()
		return fmt.Errorf("%w: %s", ErrSaveInProgress, path)
	}
	saving[key] = true
	saveMu.Unlock()
	defer func() {
		saveMu.Lock()
		delete(saving, key)
		saveMu.Unlock()
	}()

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wav-save-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}

	format := FormFormat(src, sample.SFloat32L)
	enc, err := NewEncoder(format, tmp)
	if err != nil {
		cleanup()
		return err
	}
	buf := make([]float64, 1024*src.Channels())
	for {
		n, rerr := src.Receive(buf)
		if rerr != nil && rerr != io.EOF {
			enc.abort()
			os.Remove(tmpName)
			return rerr
		}
		if n > 0 {
			if serr := enc.Send(buf[:n*src.Channels()]); serr != nil {
				enc.abort()
				os.Remove(tmpName)
				return serr
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if err := enc.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func Load(path string) (*Decoder, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	dec, e := NewDecoder(f)
	if e != nil {
		f.Close()
		return nil, e
	}
	return dec, e
}
