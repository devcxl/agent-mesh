package llmgw

import (
	"testing"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

func TestProtoToChatRequestTemperaturePresence(t *testing.T) {
	unset := protoToChatRequest(&hubv1.StreamChatRequest{})
	if unset.Temperature != nil {
		t.Fatalf("unset temperature = %v, want nil (provider default)", *unset.Temperature)
	}

	explicitZero := 0.0
	zero := protoToChatRequest(&hubv1.StreamChatRequest{Temperature: &explicitZero})
	if zero.Temperature == nil {
		t.Fatal("explicit 0.0 temperature became nil")
	}
	if *zero.Temperature != 0 {
		t.Fatalf("explicit temperature = %v, want 0", *zero.Temperature)
	}

	custom := 0.7
	nonzero := protoToChatRequest(&hubv1.StreamChatRequest{Temperature: &custom})
	if nonzero.Temperature == nil || *nonzero.Temperature != 0.7 {
		t.Fatalf("custom temperature = %v, want 0.7", nonzero.Temperature)
	}
}
