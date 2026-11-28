//go:build linux
// +build linux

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
	"log"

	"github.com/thinkski/go-v4l2"
)

// source feeds H.264 NAL units from /dev/video0 into the hub.
type source struct {
	device *v4l2.Device
	hub    *hub
}

func newSource(h *hub) *source {
	// Open device.
	dev, err := v4l2.Open("/dev/video0")
	if err != nil {
		log.Fatal(err)
	}

	// Set pixel format.
	if err := dev.SetPixelFormat(
		int(frameWidth),
		int(frameHeight),
		v4l2.V4L2_PIX_FMT_H264,
	); err != nil {
		log.Fatal(err)
	}

	// Set bitrate.
	if err := dev.SetBitrate(1500000); err != nil {
		log.Fatal(err)
	}

	return &source{device: dev, hub: h}
}

func (s *source) run() {
	// Start stream.
	if err := s.device.Start(); err != nil {
		log.Fatal(err)
	}
	defer s.device.Stop()

	for {
		select {
		case b, ok := <-s.device.C:
			if !ok {
				return
			}
			s.hub.ingest(b.Data)
			b.Release()
		case <-s.hub.done:
			return
		}
	}
}
