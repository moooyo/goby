package library

import (
	"encoding/json"

	"github.com/moooyo/goby/internal/library/metadatamodel"
)

const (
	musicSourceVersion    = metadatamodel.MusicSourceVersion
	musicSourceMaxBytes   = metadatamodel.MusicSourceMaxBytes
	musicSourceMaxEntries = metadatamodel.MusicSourceMaxEntries
)

type musicMetadataSource = metadatamodel.MusicSource

func mergeAcceptedMusicSource(localSource, musicSource []byte) ([]byte, error) {
	return metadatamodel.MergeAcceptedMusicSource(localSource, musicSource)
}

func mergeAcceptedMusicMetadata(localSource []byte, music musicMetadataSource, extracted bool) ([]byte, error) {
	return metadatamodel.MergeAcceptedMusicMetadata(localSource, music, extracted)
}

func acceptedMusicMetadataHash(music musicMetadataSource, extracted bool) (string, error) {
	return metadatamodel.AcceptedMusicMetadataHash(music, extracted)
}

func acceptedMusicMetadataName(localSource []byte, music musicMetadataSource, fallback string) (string, error) {
	return metadatamodel.AcceptedMusicMetadataName(localSource, music, fallback)
}

func acceptedMusicObjectName(local map[string]json.RawMessage, music musicMetadataSource, fallback string) (string, error) {
	return metadatamodel.AcceptedMusicObjectName(local, music, fallback)
}

func decodeAcceptedMusicSource(raw []byte) (musicMetadataSource, bool, error) {
	return metadatamodel.DecodeAcceptedMusicSource(raw)
}

func acceptedMusicStrings(raw []byte) ([]string, error) {
	return metadatamodel.AcceptedMusicStrings(raw)
}

func acceptedMusicText(raw []byte) (string, error) {
	return metadatamodel.AcceptedMusicText(raw)
}
