package voiceprint

import (
	"math"
	"testing"
)

func unitVec(vals ...float32) []float32 {
	out, err := NormalizeL2(vals)
	if err != nil {
		panic(err)
	}
	return out
}

func TestClusterUnmatchedSamples_MultiSessionAndRepresentativeOrder(t *testing.T) {
	vA1 := unitVec(1.0, 0.0, 0.0, 0.0)
	vA2 := unitVec(0.95, 0.1, 0.0, 0.0)
	vA3 := unitVec(0.92, -0.1, 0.0, 0.0)
	vB1 := unitVec(0.0, 1.0, 0.0, 0.0)
	vB2 := unitVec(0.05, 0.98, 0.0, 0.0)
	vC1 := unitVec(0.0, 0.0, 1.0, 0.0)

	samples := []UnmatchedSample{
		// Speaker A in 3 sessions; emb-a2 has highest quality + playable span so it must be representative.
		{EmbeddingID: "emb-a1", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean", SpeechMs: 8000, QualityScore: 0.75, SampleStartMs: 1000, SampleEndMs: 6000, Vector: vA1},
		{EmbeddingID: "emb-a2", SessionID: "s2", SpeakerLabel: "spk_1", SourceType: "offline_bean", SpeechMs: 14000, QualityScore: 0.94, SampleStartMs: 2000, SampleEndMs: 9000, Vector: vA2},
		{EmbeddingID: "emb-a3", SessionID: "s3", SpeakerLabel: "spk_0", SourceType: "desktop_macos", SpeechMs: 10000, QualityScore: 0.85, SampleStartMs: 0, SampleEndMs: 0, Vector: vA3},
		// Speaker B in 2 sessions.
		{EmbeddingID: "emb-b1", SessionID: "s1", SpeakerLabel: "spk_1", SourceType: "offline_bean", SpeechMs: 6000, QualityScore: 0.80, SampleStartMs: 500, SampleEndMs: 5500, Vector: vB1},
		{EmbeddingID: "emb-b2", SessionID: "s2", SpeakerLabel: "spk_0", SourceType: "offline_bean", SpeechMs: 9000, QualityScore: 0.88, SampleStartMs: 500, SampleEndMs: 5500, Vector: vB2},
		// Speaker C singleton.
		{EmbeddingID: "emb-c1", SessionID: "s3", SpeakerLabel: "spk_1", SourceType: "offline_bean", SpeechMs: 5000, QualityScore: 0.90, SampleStartMs: 0, SampleEndMs: 4000, Vector: vC1},
		// Too short (< MinUsableSpeechMs), must be ignored.
		{EmbeddingID: "emb-short", SessionID: "s4", SpeakerLabel: "spk_0", SourceType: "offline_bean", SpeechMs: 900, QualityScore: 0.99, SampleStartMs: 0, SampleEndMs: 900, Vector: vA1},
	}

	summary := ClusterUnmatchedSamples(samples, DefaultMatchThresholds())
	if summary.TotalSamples != 6 {
		t.Fatalf("TotalSamples = %d, want 6", summary.TotalSamples)
	}
	if summary.MultiSessionClusters != 2 || summary.SingletonClusters != 1 {
		t.Fatalf("cluster counts = (%d multi, %d single), want (2, 1)", summary.MultiSessionClusters, summary.SingletonClusters)
	}
	if len(summary.Clusters) != 3 {
		t.Fatalf("len(Clusters) = %d, want 3", len(summary.Clusters))
	}

	c0 := summary.Clusters[0]
	if c0.SessionCount != 3 {
		t.Fatalf("clusters[0].SessionCount = %d, want 3", c0.SessionCount)
	}
	if c0.Representative.EmbeddingID != "emb-a2" {
		t.Fatalf("clusters[0].Representative = %q, want emb-a2", c0.Representative.EmbeddingID)
	}
	if c0.Representative.Similarity != 1.0 {
		t.Fatalf("representative similarity = %v, want 1.0", c0.Representative.Similarity)
	}
	if c0.SourceTypes["offline_bean"] != 2 || c0.SourceTypes["desktop_macos"] != 1 {
		t.Fatalf("unexpected source types: %+v", c0.SourceTypes)
	}

	c1 := summary.Clusters[1]
	if c1.SessionCount != 2 || c1.Representative.EmbeddingID != "emb-b2" {
		t.Fatalf("clusters[1] = (%d, %q), want (2, emb-b2)", c1.SessionCount, c1.Representative.EmbeddingID)
	}

	c2 := summary.Clusters[2]
	if c2.SessionCount != 1 || c2.Representative.EmbeddingID != "emb-c1" {
		t.Fatalf("clusters[2] = (%d, %q), want (1, emb-c1)", c2.SessionCount, c2.Representative.EmbeddingID)
	}
}

func TestClusterUnmatchedSamples_PreventsSameSessionAndChaining(t *testing.T) {
	// Identical vectors in the same session must stay separate clusters.
	v := unitVec(1, 0, 0, 0)
	sameSession := ClusterUnmatchedSamples([]UnmatchedSample{
		{EmbeddingID: "e1", SessionID: "s1", SpeakerLabel: "spk_0", SpeechMs: 6000, QualityScore: 0.9, SampleStartMs: 0, SampleEndMs: 5000, Vector: v},
		{EmbeddingID: "e2", SessionID: "s1", SpeakerLabel: "spk_1", SpeechMs: 6000, QualityScore: 0.8, SampleStartMs: 5000, SampleEndMs: 10000, Vector: v},
	}, DefaultMatchThresholds())
	if len(sameSession.Clusters) != 2 {
		t.Fatalf("same-session samples should not merge, got %d clusters", len(sameSession.Clusters))
	}

	// Chaining check: A ~ B (~0.707) and B ~ C (~0.707), but A . C = 0 (< 0.55).
	vA := unitVec(1, 0, 0, 0)
	vB := unitVec(float32(math.Sqrt(0.5)), float32(math.Sqrt(0.5)), 0, 0)
	vC := unitVec(0, 1, 0, 0)
	chained := ClusterUnmatchedSamples([]UnmatchedSample{
		{EmbeddingID: "ea", SessionID: "s1", SpeakerLabel: "spk_0", SpeechMs: 8000, QualityScore: 0.95, SampleStartMs: 0, SampleEndMs: 5000, Vector: vA},
		{EmbeddingID: "eb", SessionID: "s2", SpeakerLabel: "spk_0", SpeechMs: 8000, QualityScore: 0.85, SampleStartMs: 0, SampleEndMs: 5000, Vector: vB},
		{EmbeddingID: "ec", SessionID: "s3", SpeakerLabel: "spk_0", SpeechMs: 8000, QualityScore: 0.75, SampleStartMs: 0, SampleEndMs: 5000, Vector: vC},
	}, DefaultMatchThresholds())
	if len(chained.Clusters) != 2 {
		t.Fatalf("chaining should be prevented, got %d clusters", len(chained.Clusters))
	}
	if chained.Clusters[0].SessionCount != 2 || chained.Clusters[1].SessionCount != 1 {
		t.Fatalf("unexpected cluster sizes: %d, %d", chained.Clusters[0].SessionCount, chained.Clusters[1].SessionCount)
	}
}
