package main

import "testing"

func TestPublishTargetsAdvancesPublishVersionAfterStore(t *testing.T) {
	s := &supervisor{}
	p := webProvider{snapshot: s.targetSnap.Load, publishVersion: s.targetPub.Load}
	before := p.PublishVersion()
	s.publishTargets()
	if s.targetSnap.Load() == nil {
		t.Fatal("snapshot not published")
	}
	if p.PublishVersion() == before {
		t.Fatal("publish version did not advance")
	}
}
