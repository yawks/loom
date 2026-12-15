package core

import "fmt"

// ReauthenticationErrorChecker lets a provider interpret its native errors.
// Network failures and permission errors must not require a new login.
type ReauthenticationErrorChecker interface {
	RequiresReauthentication(error) bool
}

func RequiresReauthentication(provider Provider, err error) bool {
	checker, ok := provider.(ReauthenticationErrorChecker)
	return err != nil && ok && checker.RequiresReauthentication(err)
}

// SyncFailureEvent keeps failure reporting consistent across reconnect and sync.
// Technical details remain available without hiding the action the user needs.
func SyncFailureEvent(provider Provider, instanceID string, err error) SyncStatusEvent {
	status := SyncStatusError
	message := fmt.Sprintf("Synchronization failed. Please try again: %v", err)
	if RequiresReauthentication(provider, err) {
		status = SyncStatusNeedsReauth
		message = fmt.Sprintf("Authentication failed. Please sign in again in the provider settings: %v", err)
	}
	return SyncStatusEvent{InstanceID: instanceID, Status: status, Message: message, Progress: -1}
}
