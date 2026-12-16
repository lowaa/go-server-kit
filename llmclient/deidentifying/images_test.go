package deidentifying

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/llmclient"
)

// receipt is a PNG's signature and a scrap of what follows it: enough to
// read as a PNG, which is all a request's checks look at.
var receipt = llmclient.Image{MediaType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")}

func TestComplete_RefusesImages(t *testing.T) {
	inner := &fakeCompleter{answer: echoUser}
	c := newT(t, inner)

	_, err := c.Complete(withPerson(context.Background()), &llmclient.Request{
		User: "Read the receipt", Images: []llmclient.Image{receipt}})
	require.ErrorIs(t, err, ErrImagesNotDeidentified)
	assert.Empty(t, inner.sent, "nothing is sent")

	raw, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: firstName + " fell"})
	require.NoError(t, err, "a request without images still goes")
	require.Len(t, inner.sent, 1)
	assert.NotContains(t, inner.sent[0].User, firstName)
	assert.JSONEq(t, `{"notes":"`+firstName+` fell"}`, string(raw))
}

func TestChat_RefusesImagesAnywhereInTheConversation(t *testing.T) {
	inner := &fakeChatter{answer: reply("ok")}
	c := newChatT(t, inner)

	_, err := c.Chat(withPerson(context.Background()), &llmclient.ChatRequest{Messages: []llmclient.Message{
		{Role: llmclient.RoleUser, Content: "Read the receipt", Images: []llmclient.Image{receipt}},
		{Role: llmclient.RoleAssistant, Content: "Which part?"},
		{Role: llmclient.RoleUser, Content: "The total"},
	}})
	require.ErrorIs(t, err, ErrImagesNotDeidentified)
	assert.Empty(t, inner.sent, "nothing is sent")

	_, err = c.Chat(withPerson(context.Background()), &llmclient.ChatRequest{Messages: []llmclient.Message{
		{Role: llmclient.RoleUser, Content: "Read the receipt"},
		{Role: llmclient.RoleAssistant, Content: "Done", Images: []llmclient.Image{{MediaType: "image/gif"}}},
	}})
	require.ErrorIs(t, err, ErrImagesNotDeidentified, "even images the request couldn't carry")
	assert.Empty(t, inner.sent, "nothing is sent")

	resp, err := c.Chat(withPerson(context.Background()), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: firstName + " fell"}}})
	require.NoError(t, err, "a conversation without images still goes")
	require.Len(t, inner.sent, 1)
	assert.NotContains(t, inner.last().Messages[0].Content, firstName)
	assert.Equal(t, "ok", resp.Message.Content)
}

// Turned off, nothing is claimed (Info says Deidentified: false), so images
// go as everything else does.
func TestImagesPassThroughWhenDeidentificationIsOff(t *testing.T) {
	inner := &fakeCompleter{}
	c := newT(t, inner, WithoutDeidentification())
	req := &llmclient.Request{User: "Read the receipt", Images: []llmclient.Image{receipt}}
	_, err := c.Complete(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, req, inner.sent[0])

	chatInner := &fakeChatter{}
	chat := newChatT(t, chatInner, WithoutDeidentification())
	chatReq := &llmclient.ChatRequest{Messages: []llmclient.Message{
		{Role: llmclient.RoleUser, Content: "Read the receipt", Images: []llmclient.Image{receipt}}}}
	_, err = chat.Chat(context.Background(), chatReq)
	require.NoError(t, err)
	assert.Equal(t, chatReq, chatInner.last())
}
