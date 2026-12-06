package deltachat

import (
	"Loom/pkg/core"
	"Loom/pkg/models"
	"fmt"
)

func unsupported(name string) error {
	return fmt.Errorf("deltachat: %s is not supported by this integration", name)
}
func (p *Provider) GetThreads(string) ([]models.Message, error) { return nil, unsupported("threads") }
func (p *Provider) EditMessage(string, string, string) (*models.Message, error) {
	return nil, unsupported("edit message")
}
func (p *Provider) DeleteMessage(string, string) error          { return unsupported("delete message") }
func (p *Provider) AddReaction(string, string, string) error    { return unsupported("reactions") }
func (p *Provider) RemoveReaction(string, string, string) error { return unsupported("reactions") }
func (p *Provider) SendTypingIndicator(string, bool) error      { return unsupported("typing indicators") }
func (p *Provider) CreateGroup(string, []string) (*models.Conversation, error) {
	return nil, unsupported("create group")
}
func (p *Provider) UpdateGroupName(string, string) error { return unsupported("rename group") }
func (p *Provider) AddGroupParticipants(string, []string) error {
	return unsupported("add participants")
}
func (p *Provider) RemoveGroupParticipants(string, []string) error {
	return unsupported("remove participants")
}
func (p *Provider) LeaveGroup(string) error                   { return unsupported("leave group") }
func (p *Provider) PromoteGroupAdmins(string, []string) error { return unsupported("admin roles") }
func (p *Provider) DemoteGroupAdmins(string, []string) error  { return unsupported("admin roles") }
func (p *Provider) GetGroupParticipants(string) ([]models.GroupParticipant, error) {
	return nil, unsupported("group participants")
}
func (p *Provider) CreateGroupInviteLink(string) (string, error) {
	return "", unsupported("invite links")
}
func (p *Provider) RevokeGroupInviteLink(string) error { return unsupported("invite links") }
func (p *Provider) JoinGroupByInviteLink(string) (*models.Conversation, error) {
	return nil, unsupported("join group")
}
func (p *Provider) JoinGroupByInviteMessage(string) (*models.Conversation, error) {
	return nil, unsupported("join group")
}
func (p *Provider) PinConversation(string) error    { return unsupported("pin conversation") }
func (p *Provider) UnpinConversation(string) error  { return unsupported("unpin conversation") }
func (p *Provider) MuteConversation(string) error   { return unsupported("mute conversation") }
func (p *Provider) UnmuteConversation(string) error { return unsupported("unmute conversation") }
func (p *Provider) GetConversationState(string) (*models.Conversation, error) {
	return nil, unsupported("conversation state")
}
func (p *Provider) SendRetryReceipt(string, string) error { return unsupported("retry receipts") }
func (p *Provider) SendStatusMessage(string, *core.Attachment) (*models.Message, error) {
	return nil, unsupported("status messages")
}
func (p *Provider) GetCustomEmojis() (map[string]string, error) { return nil, nil }
func (p *Provider) GetAuthQRCode() (string, error) {
	return "", unsupported("QR pairing; import an existing profile backup")
}
func (p *Provider) RefreshContact(value string) error {
	id, err := p.parseID(value, false)
	if err != nil {
		return err
	}
	p.schedule(id)
	return nil
}
