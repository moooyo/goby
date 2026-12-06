package introdetect

const (
	visualSequencePrefix  = 120 * TicksPerSecond
	visualSequenceMinimum = 8 * TicksPerSecond
	visualSequenceMaximum = 90 * TicksPerSecond
	visualSequenceGap     = 21 * TicksPerSecond / 10
)

func normalizeOptions(o Options) (Options, bool) {
	if o == (Options{}) {
		o = DefaultOptions()
	}
	if o.MaxEpisodes < 3 || o.MaxEpisodes > 32 || o.MinSupport < 3 || o.MinSupport > o.MaxEpisodes ||
		o.MaxAudioSamples < 1 || o.MaxAudioSamples > 8192 || o.MaxVisualSamples < 1 || o.MaxVisualSamples > 4096 ||
		o.MaxFeatureBytes < 1024 || o.MaxFeatureBytes > 768<<10 || o.MaxComparisons < 1 || o.MaxComparisons > 200_000_000 ||
		o.MaxOffsetCandidates < 1 || o.MaxOffsetCandidates > 12 || o.MaxCandidatesPerPair < 1 || o.MaxCandidatesPerPair > 32 ||
		o.MaxGroups < 1 || o.MaxGroups > 256 || o.WindowTicks < 15*TicksPerSecond || o.WindowTicks > 600*TicksPerSecond ||
		o.MinDurationTicks < 5*TicksPerSecond || o.MaxDurationTicks < o.MinDurationTicks || o.MaxDurationTicks > o.WindowTicks ||
		o.AutoMinDurationTicks < o.MinDurationTicks || o.AutoMinDurationTicks > o.MaxDurationTicks ||
		o.OffsetBinTicks < TicksPerSecond/20 || o.OffsetBinTicks > 2*TicksPerSecond ||
		o.AudioAlignmentTicks < 1 || o.AudioAlignmentTicks > 2*TicksPerSecond ||
		o.MaxAudioGapTicks < 0 || o.MaxAudioGapTicks > 2*TicksPerSecond ||
		o.VisualAlignmentTicks < 1 || o.VisualAlignmentTicks > 2*TicksPerSecond ||
		o.MaxVisualGapTicks < o.VisualAlignmentTicks || o.MaxVisualGapTicks > 5*TicksPerSecond ||
		o.BoundaryToleranceTicks < 1 || o.BoundaryToleranceTicks > 10*TicksPerSecond ||
		o.MaxAudioHamming < 0 || o.MaxAudioHamming > 8 || o.MaxVisualHamming < 0 || o.MaxVisualHamming > 24 ||
		o.MinAudioAgreement < 800 || o.MinAudioAgreement > 1000 || o.MinVisualAgreement < 650 || o.MinVisualAgreement > 1000 ||
		o.MinAudioInformation < 400 || o.MinAudioInformation > 1000 ||
		o.MinAudioSimilarity < 750 || o.MinAudioSimilarity > 1000 || o.MinVisualSimilarity < 750 || o.MinVisualSimilarity > 1000 ||
		o.MinVisualContrast < 1 || o.MinVisualContrast > 1000 || o.MinVisualSamples < 4 || o.MinVisualSamples > 128 ||
		o.MinVisualTransitions < 2 || o.MinVisualTransitions > 32 ||
		o.MinVisualChangeCoverage < 100 || o.MinVisualChangeCoverage > 1000 || o.MaxVisualDominance < 200 || o.MaxVisualDominance > 900 ||
		o.VisualBandTicks < TicksPerSecond || o.VisualBandTicks > 10*TicksPerSecond ||
		o.MinVisualBandMatchedPermille < 1 || o.MinVisualBandMatchedPermille > 1000 ||
		o.MinVisualAnchorTicks < TicksPerSecond/2 || o.MinVisualAnchorTicks > o.VisualBandTicks ||
		o.MaxVisualUnconfirmedGapTicks < 0 || o.MaxVisualUnconfirmedGapTicks > 5*TicksPerSecond ||
		o.MaxVisualAnchorEdgeGapTicks < 0 || o.MaxVisualAnchorEdgeGapTicks > 5*TicksPerSecond ||
		o.VisualStateRadius < 0 || o.VisualStateRadius > 16 || o.MinVisualStates < 4 || o.MinVisualStates > 32 ||
		o.MinVisualStateAnchorTicks < TicksPerSecond/2 || o.MinVisualStateAnchorTicks > 10*TicksPerSecond ||
		o.MaxVisualStateDominancePermille < 200 || o.MaxVisualStateDominancePermille > 900 {
		return Options{}, false
	}
	return o, true
}

// ValidateCandidateEvidence validates the current-version metric domain for
// both review and qualified observations. Only qualified observations must
// satisfy the joint evidence policy. It does not validate identities, clique
// membership, group IDs or a caller's publication authority.
func ValidateCandidateEvidence(candidate Candidate, options Options) bool {
	o, ok := normalizeOptions(options)
	if !ok || candidate.Status != Qualified && candidate.Status != Review || !validEvidenceMetrics(candidate.Metrics) {
		return false
	}
	if candidate.VisualEvidence != nil {
		m := *candidate.VisualEvidence
		duration := candidate.Interval.EndTicks - candidate.Interval.StartTicks
		return validVisualMeasurementPolicy(m) && candidate.Metrics == (Metrics{}) && len(candidate.Reasons) == 0 &&
			candidate.Status == Qualified && candidate.Interval.StartTicks >= 0 &&
			candidate.Interval.EndTicks <= visualSequencePrefix && duration >= visualSequenceMinimum &&
			duration <= visualSequenceMaximum && m.Samples >= 16 && m.Samples <= 4096 &&
			m.CoveragePermille >= 850 && m.CoveragePermille <= 1000 && m.Transitions >= 3 && m.Transitions < m.Samples &&
			m.DistinctStates >= 4 && m.DistinctStates <= m.Samples && m.DominantStatePermille >= 0 && m.DominantStatePermille <= 650 &&
			m.MaxLumaRMSPermille >= 0 && m.MaxLumaRMSPermille <= 550 && m.MaxCenterRMSPermille >= 0 && m.MaxCenterRMSPermille <= 650 &&
			m.MaxGapTicks > 0 && m.MaxGapTicks <= visualSequenceGap && m.PairCount >= 3 && m.PairCount <= 496
	}
	if candidate.Status == Review {
		return true
	}
	return len(candidate.Reasons) == 0 && candidate.Interval.EndTicks-candidate.Interval.StartTicks >= o.AutoMinDurationTicks && qualifiedEvidence(candidate.Metrics, o)
}

func validVisualMeasurementPolicy(metrics VisualSequenceMetrics) bool {
	if metrics.MeasurementPolicy == VisualMeasurementCoarse {
		return metrics.CalibrationDigest == ""
	}
	if metrics.MeasurementPolicy != VisualMeasurementCalibrated || len(metrics.CalibrationDigest) != 64 {
		return false
	}
	for _, character := range metrics.CalibrationDigest {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func validEvidenceMetrics(m Metrics) bool {
	for _, value := range []int{m.AudioAgreementPermille, m.AudioInformativePermille, m.AudioSimilarityPermille,
		m.VisualAgreementPermille, m.VisualSimilarityPermille, m.VisualCoveragePermille,
		m.VisualChangeCoveragePermille, m.VisualDominancePermille, m.VisualMinBandMatchedPermille,
		m.VisualMatchedTimePermille, m.VisualContradictedTimePermille, m.VisualUnobservableTimePermille,
		m.VisualDominantStatePermille} {
		if value < 0 || value > 1000 {
			return false
		}
	}
	for _, value := range []int64{m.VisualMaxUnconfirmedGapTicks, m.VisualStartAnchorGapTicks, m.VisualEndAnchorGapTicks} {
		if value < 0 || value > 600*TicksPerSecond {
			return false
		}
	}
	return m.AudioSamples >= 0 && m.AudioSamples <= 8192 && m.AudioDistinct >= 0 && m.AudioDistinct <= m.AudioSamples &&
		m.VisualSamples >= 0 && m.VisualSamples <= 4096 && m.VisualTransitions >= 0 && m.VisualTransitions <= 4096 &&
		m.VisualAnchorCount >= 0 && m.VisualAnchorCount <= 4096 && m.VisualDistinctStates >= 0 && m.VisualDistinctStates <= 4096 &&
		m.PairCount >= 0 && m.PairCount <= 496 && m.BoundaryUncertaintyTicks >= 0 && m.BoundaryUncertaintyTicks <= 30*TicksPerSecond
}

// qualifiedEvidence is shared by the matcher and persisted-result validator.
// The legacy adjacent-change diagnostics are deliberately absent from this gate.
func qualifiedEvidence(m Metrics, o Options) bool {
	return validEvidenceMetrics(m) && m.AudioDistinct >= 12 && m.AudioAgreementPermille >= o.MinAudioAgreement &&
		m.AudioInformativePermille >= o.MinAudioInformation && m.AudioSimilarityPermille >= o.MinAudioSimilarity &&
		m.VisualSamples >= o.MinVisualSamples && m.VisualCoveragePermille >= 700 &&
		m.VisualAgreementPermille >= o.MinVisualAgreement && m.VisualSimilarityPermille >= o.MinVisualSimilarity &&
		m.VisualMatchedTimePermille >= o.MinVisualAgreement && m.VisualMinBandMatchedPermille >= o.MinVisualBandMatchedPermille &&
		m.VisualAnchorCount > 0 && m.VisualMaxUnconfirmedGapTicks <= o.MaxVisualUnconfirmedGapTicks &&
		m.VisualStartAnchorGapTicks <= o.MaxVisualAnchorEdgeGapTicks && m.VisualEndAnchorGapTicks <= o.MaxVisualAnchorEdgeGapTicks &&
		m.VisualDistinctStates >= o.MinVisualStates && m.VisualDominantStatePermille <= o.MaxVisualStateDominancePermille
}
