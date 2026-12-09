package publish

// grokEvidence is Grok's shipped evidence. Grok has no sender, so it
// registers its rows without a publish adapter.
var grokEvidence = []Evidence{
	{Vendor: "grok", Version: "1.0.106", Platform: "darwin-arm64", Mode: "interactive", ManifestRev: "grok-1",
		Capability: "turn_end", ResultRef: "conformance:TestGrokInteractiveTurnEndConformance@688e755", CheckedAtMS: 1796800142677},
}
