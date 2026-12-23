package googlemessages

import (
	"fmt"
	"testing"
	"time"
)

func TestFullMediaRequestCooldown(t *testing.T) {
	p := NewProvider()
	now := time.Unix(1000, 0)
	if !p.claimFullMediaRequest("message\x00action", now) {
		t.Fatal("first request rejected")
	}
	if p.claimFullMediaRequest("message\x00action", now.Add(time.Hour)) {
		t.Fatal("in-flight request must not expire")
	}
	p.finishFullMediaRequest("message\x00action", now)
	if p.claimFullMediaRequest("message\x00action", now.Add(3*time.Second)) {
		t.Fatal("message update retriggered a completed request")
	}
	if !p.claimFullMediaRequest("message\x00other-action", now) {
		t.Fatal("different media action should remain eligible")
	}
	if !p.claimFullMediaRequest("message\x00action", now.Add(fullMediaRetryInterval)) {
		t.Fatal("media must remain retryable after cooldown")
	}
}

func TestFullMediaRequestsBoundedAndIsolated(t *testing.T) {
	p := NewProvider()
	other := NewProvider()
	now := time.Unix(1000, 0)
	for i := 0; i < maxFullMediaRequests; i++ {
		if !p.claimFullMediaRequest(fmt.Sprint(i), now) {
			t.Fatal("request below limit rejected")
		}
	}
	if p.claimFullMediaRequest("overflow", now) {
		t.Fatal("concurrency limit exceeded")
	}
	if !other.claimFullMediaRequest("0", now) {
		t.Fatal("provider instances must not share request state")
	}
	p.finishFullMediaRequest("0", now)
	if !p.claimFullMediaRequest("overflow", now) {
		t.Fatal("completed request did not release concurrency slot")
	}
	p.finishFullMediaRequest("overflow", now)
	p.claimFullMediaRequest("new", now.Add(fullMediaRetryInterval))
	if _, exists := p.fullMediaRequests["0"]; exists {
		t.Fatal("expired cooldown entries should be pruned")
	}
}
