package temporalruntime

import (
	"context"
	"testing"

	"github.com/Origens-Dev/gobeyond/agents/voice"
)

func TestKickGeminiLiveOpeningOnAttachSendsDefaultTurn(t *testing.T) {
	session := newFakeLiveSession()
	handle := &geminiLiveHandle{session: session}
	if err := KickGeminiLiveOpeningOnAttach(handle); err != nil {
		t.Fatal(err)
	}
	if len(session.inputs) != 1 || session.inputs[0].Text != DefaultGeminiLiveOpeningTurn {
		t.Fatalf("inputs=%#v", session.inputs)
	}
}

func TestKickGeminiLiveOpeningOnAttachRejectsWrongHandle(t *testing.T) {
	if err := KickGeminiLiveOpeningOnAttach(fakeSessionHandle{}); err == nil {
		t.Fatal("expected error for non-gemini handle")
	}
}

type fakeSessionHandle struct{}

func (fakeSessionHandle) Run(context.Context) error { return nil }
func (fakeSessionHandle) Close() error             { return nil }

var _ voice.SessionHandle = fakeSessionHandle{}