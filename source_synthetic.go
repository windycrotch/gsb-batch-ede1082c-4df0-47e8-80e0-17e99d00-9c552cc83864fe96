//go:build !linux
// +build !linux

// BerryMSE: Low-latency live video via Media Source Extensions (MSE)
// Copyright (C) 2020 Chris Hiszpanski
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"time"
)

// syntheticFrameInterval matches a ~30 fps camera; the BMFF writer
// assumes 330/10000 s (33 ms) per sample.
const syntheticFrameInterval = 33 * time.Millisecond

// idrInterval emits an IDR frame roughly once per second so newly
// joining viewers become decodable without a long wait.
const idrInterval = 30

// source is a synthetic H.264 NAL generator used on platforms without a
// V4L2 camera (e.g. a laptop running the test suite). It emits Annex B
// framed NAL units with the same shape the hub expects from a real
// device: an IDR (type 5) every idrInterval frames, non-IDR slices
// (type 1) in between.
type source struct {
	hub   *hub
	count uint64
}

func newSource(h *hub) *source {
	return &source{hub: h}
}

func (s *source) run() {
	ticker := time.NewTicker(syntheticFrameInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.hub.ingest(s.nextNAL())
		case <-s.hub.done:
			return
		}
	}
}

// nextNAL builds one Annex B NAL unit: 4-byte start code followed by a
// minimal H.264 NAL header byte (forbidden_zero=0, nal_ref_idc=2,
// nal_unit_type 5 or 1) and a payload whose bytes vary per frame.
func (s *source) nextNAL() []byte {
	s.count++

	nalType := byte(nalTypeNonIDRCodedSlice)
	if s.count%idrInterval == 1 {
		nalType = byte(nalTypeIDRCodedSlice)
	}
	header := byte(0x40) | nalType // nal_ref_idc = 2

	nal := make([]byte, 4+8)
	nal[0], nal[1], nal[2], nal[3] = 0x00, 0x00, 0x00, 0x01
	nal[4] = header
	nal[5] = byte(s.count >> 24)
	nal[6] = byte(s.count >> 16)
	nal[7] = byte(s.count >> 8)
	nal[8] = byte(s.count)
	nal[9] = 0xaa
	nal[10] = 0xbb
	nal[11] = 0xcc
	return nal
}
