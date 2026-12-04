package introdetect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// visualFallbackGroups uses its own complete visual witness only when the
// acoustic pipeline found no group. Ambiguous visual windows are not published;
// the diagnostic discovery result retains them for inspection.
func visualFallbackGroups(cohort Cohort, episodes []Episode, o Options, limited map[string]bool, budget *workBudget, diagnostics *diagnosticsCollector) ([]Group, map[string]string, error) {
	diagnostics.visualConsidered()
	if o != DefaultOptions() {
		diagnostics.visualSkipped("non_default_options")
		return nil, nil, nil
	}
	ready := 0
	for _, e := range episodes {
		if len(e.Refinement) >= 16 {
			ready++
			continue
		}
		for _, s := range e.Visual {
			if sequenceUsable(s) {
				ready++
				break
			}
		}
	}
	if ready < o.MinSupport {
		diagnostics.visualSkipped("insufficient_ready_sources")
		return nil, nil, nil
	}
	if budget.used >= budget.limit {
		return nil, nil, ErrLimit
	}
	remaining := o
	remaining.MaxComparisons = budget.limit - budget.used
	diagnostics.visualStarted()
	visual, err := discoverVisualSequences(budget.ctx, cohort, remaining, diagnostics)
	if err != nil {
		return nil, nil, err
	}
	budget.used += visual.Comparisons
	if diagnostics != nil {
		diagnostics.value.Visual.Counts.DiscoveryGroups = len(visual.Groups)
	}
	if visual.SearchLimited {
		diagnostics.visualSkipped("visual_search_limited")
		return nil, nil, nil
	}
	groups := []Group{}
	witnesses := []VisualSequenceGroup{}
	for _, value := range visual.Groups {
		allowed := true
		for _, member := range value.Members {
			allowed = allowed && !limited[member.SourceKey]
		}
		if !allowed {
			if diagnostics != nil {
				diagnostics.value.Visual.Counts.LimitedSourceRejected++
			}
			continue
		}
		if group, ok := visualPublicationGroup(value, cohort.Key, episodes, o); ok {
			groups = append(groups, group)
			witnesses = append(witnesses, value)
		} else if diagnostics != nil {
			diagnostics.value.Visual.Counts.PublicationRejected++
		}
	}
	selection, err := selectVisualWitnesses(groups, budget)
	if err != nil {
		return nil, nil, err
	}
	ambiguous := diagnostics.visualOriginalSelection(selection)
	recovered, err := recoverVisualConsensus(witnesses, episodes, selection, budget)
	if err != nil {
		return nil, nil, err
	}
	if diagnostics != nil {
		diagnostics.value.Visual.Counts.RecoveryGroups = len(recovered)
	}
	recoveredGroups := make([]Group, 0, len(recovered))
	recoveredIDs := map[string]bool{}
	for _, value := range recovered {
		if group, ok := visualPublicationGroup(value, cohort.Key, episodes, o); ok {
			if !recoveredIDs[group.ID] {
				recoveredGroups = append(recoveredGroups, group)
				recoveredIDs[group.ID] = true
			}
		} else if diagnostics != nil {
			diagnostics.value.Visual.Counts.PublicationRejected++
		}
	}
	recoveredSelection, err := selectVisualWitnesses(recoveredGroups, budget)
	if err != nil {
		return nil, nil, err
	}
	for source, groupID := range recoveredSelection {
		if original, exists := selection[source]; exists && original == "" && groupID != "" {
			selection[source] = groupID
		}
	}
	groups = append(groups, recoveredGroups...)
	selectedGroups := make(map[string]bool, len(selection))
	for _, groupID := range selection {
		if groupID != "" {
			selectedGroups[groupID] = true
		}
	}
	retained := make([]Group, 0, len(selectedGroups))
	for _, group := range groups {
		if selectedGroups[group.ID] {
			retained = append(retained, group)
			delete(selectedGroups, group.ID)
		}
	}
	diagnostics.visualCompleted(selection, ambiguous, len(retained))
	return retained, selection, nil
}

func visualPublicationGroup(value VisualSequenceGroup, cohort string, episodes []Episode, o Options) (Group, bool) {
	if len(value.Members) == 0 {
		return Group{}, false
	}
	metrics := value.Metrics
	group := Group{Status: Qualified, Reasons: []Reason{}, Members: append([]Support(nil), value.Members...), VisualEvidence: &metrics}
	for _, e := range episodes {
		if e.SourceKey == group.Members[0].SourceKey {
			group.AlgorithmProfile = e.AlgorithmProfile
			break
		}
	}
	calibrationDigest := metrics.CalibrationDigest
	if calibrationDigest == "" && value.Calibration != nil {
		calibrationDigest = visualCalibrationDigest(value)
	}
	identity, _ := json.Marshal(struct {
		Version, Policy, Cohort, Profile string
		CalibrationDigest                string
		Members                          []Support
		Evidence                         VisualSequenceMetrics
	}{Version, VisualSequenceVersion, cohort, group.AlgorithmProfile, calibrationDigest, group.Members, metrics})
	digest := sha256.Sum256(identity)
	group.ID = "intro-visual-v5-" + hex.EncodeToString(digest[:])
	for _, member := range group.Members {
		candidate := Candidate{Interval: member.Interval, Status: Qualified, Reasons: []Reason{}, Support: group.Members, VisualEvidence: &metrics}
		if !ValidateCandidateEvidence(candidate, o) {
			return Group{}, false
		}
	}
	return group, true
}

// Each source selects an existing complete witness. Different support cliques
// for one nested interval do not imply competing openings. Crossing or disjoint
// windows remain ambiguous, and no interval or support membership is combined.
func selectVisualWitnesses(groups []Group, budget *workBudget) (map[string]string, error) {
	type reference struct {
		group    int
		interval Interval
	}
	bySource := map[string][]reference{}
	for index, group := range groups {
		for _, member := range group.Members {
			if err := budget.spend(); err != nil {
				return nil, err
			}
			bySource[member.SourceKey] = append(bySource[member.SourceKey], reference{index, member.Interval})
		}
	}
	selection := map[string]string{}
	for source, references := range bySource {
		compatible := true
		for i, a := range references {
			for _, b := range references[i+1:] {
				if err := budget.spend(); err != nil {
					return nil, err
				}
				if !nestedVisualIntervals(a.interval, b.interval) {
					compatible = false
					break
				}
			}
			if !compatible {
				break
			}
		}
		if !compatible {
			// Presence with an empty ID records actual visual ambiguity even
			// when no other source retains either supporting group.
			selection[source] = ""
			continue
		}
		best := references[0]
		for _, candidate := range references[1:] {
			if preferVisualPublication(groups[candidate.group], candidate.interval, groups[best.group], best.interval) {
				best = candidate
			}
		}
		selection[source] = groups[best.group].ID
	}
	return selection, nil
}

func nestedVisualIntervals(a, b Interval) bool {
	contains := func(outer, inner Interval) bool {
		return outer.StartTicks <= inner.StartTicks+visualSequenceResidual && outer.EndTicks >= inner.EndTicks-visualSequenceResidual
	}
	return contains(a, b) || contains(b, a)
}

func preferVisualPublication(a Group, ar Interval, b Group, br Interval) bool {
	if a.VisualEvidence.CoveragePermille != b.VisualEvidence.CoveragePermille {
		return a.VisualEvidence.CoveragePermille > b.VisualEvidence.CoveragePermille
	}
	if a.VisualEvidence.MaxLumaRMSPermille != b.VisualEvidence.MaxLumaRMSPermille {
		return a.VisualEvidence.MaxLumaRMSPermille < b.VisualEvidence.MaxLumaRMSPermille
	}
	if ar.StartTicks != br.StartTicks {
		return ar.StartTicks < br.StartTicks
	}
	if ar.EndTicks != br.EndTicks {
		return ar.EndTicks < br.EndTicks
	}
	return a.ID < b.ID
}
