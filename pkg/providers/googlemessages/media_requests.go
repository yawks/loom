package googlemessages

import (
	"errors"
	"time"
)

var errMediaNotAvailable = errors.New("media is not available yet")

const (
	fullMediaRetryInterval = 5 * time.Minute
	maxFullMediaRequests   = 4
)

type fullMediaRequest struct {
	inFlight bool
	retryAt  time.Time
}

// Keep a cooldown after completion as well as an in-flight guard: requesting a
// full image can itself cause another message update with media still missing.
// Bound concurrent network work and discard expired entries on the next claim.
func (p *Provider) claimFullMediaRequest(id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fullMediaRequests == nil {
		p.fullMediaRequests = make(map[string]fullMediaRequest)
	}
	inFlight := 0
	for key, request := range p.fullMediaRequests {
		if request.inFlight {
			inFlight++
		} else if !now.Before(request.retryAt) {
			delete(p.fullMediaRequests, key)
		}
	}
	if _, exists := p.fullMediaRequests[id]; exists || inFlight >= maxFullMediaRequests {
		return false
	}
	p.fullMediaRequests[id] = fullMediaRequest{inFlight: true}
	return true
}

func (p *Provider) finishFullMediaRequest(id string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fullMediaRequests[id] = fullMediaRequest{retryAt: now.Add(fullMediaRetryInterval)}
}
