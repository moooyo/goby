//go:build ignore

// Package actual WebCodecs samples with the production CMAF muxer for Playwright.
package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func main() {
	var input struct {
		Config  []byte
		Samples [][]byte
	}
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		log.Fatal(err)
	}
	write := func(name string, data []byte, err error) {
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(os.Args[1], name), data, 0600); err != nil {
			log.Fatal(err)
		}
	}
	cfg := cmaf.TrackConfig{TrackID: 1, Codec: cmaf.CodecH264, Width: 320, Height: 180, Timescale: 24, Duration: 288, CodecConfig: input.Config, NALLengthSize: 4}
	init, err := cmaf.BuildVideoOnlyInitSegment(cfg)
	write("init.mp4", init, err)
	if len(input.Samples) != 288 {
		log.Fatal("expected twelve seconds at 24 fps")
	}
	for i := 0; i < 3; i++ {
		track := cmaf.SegmentTrack{TrackID: 1, Codec: cfg.Codec, Timescale: cfg.Timescale, BaseMediaDecodeTime: uint64(i * 96)}
		for j, data := range input.Samples[i*96 : (i+1)*96] {
			track.Samples = append(track.Samples, cmaf.Sample{Data: data, Duration: 1, IsSync: j == 0})
		}
		// Exercise continuation fragments using a smaller byte target, not a different muxer.
		body, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(uint32(1+i*96), track, cmaf.FragmentBudget{TargetBytes: 4096})
		write(strconv.Itoa(i)+".m4s", body, err)
	}
}
