package main

import (
	"Loom/pkg/integrations"
	"context"
)

func (a *App) GetAIConnections() []integrations.Connection {
	return integrations.Connections()
}

// OpenAIConnection opens a prefilled composer, never submits a message.
func (a *App) OpenAIConnection(connectionID, prompt string) error {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return integrations.Open(ctx, connectionID, prompt)
}
