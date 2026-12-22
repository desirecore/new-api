package model

import "testing"

func TestModelPricingVersionAcrossUpgrades(t *testing.T) {
	// Old editor snapshots remain valid when the configured rate is unchanged.
	const previous = "129ef3f88791cb3b8f7ff744011774baff3b89cac69f24809f16a361fd62fc6c"
	if got := ModelPricingVersion(PricingValues{"ModelRatio": 3.0}); got != previous {
		t.Fatalf("incompatible pricing version %s", got)
	}
	if ModelPricingVersion(PricingValues{"ModelRatio": 4.0}) == previous {
		t.Fatal("a changed rate must invalidate older editor snapshots")
	}
}
