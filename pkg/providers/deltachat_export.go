package providers

import (
	"Loom/pkg/core"
	"Loom/pkg/providers/deltachat"
)

func NewDeltaChatProvider() core.Provider { return deltachat.NewProvider() }
