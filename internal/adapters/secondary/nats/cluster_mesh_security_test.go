package nats_test

import (
	"context"
	"strings"
	"testing"

	natsAdapter "hydrastream/internal/adapters/secondary/nats"
	"hydrastream/internal/domain"
)

func TestClusterKVSanitizesCredentialsAndPreservesCredentialRef(t *testing.T) {
	t.Setenv("NATS_AUTH_TOKEN", "")
	srv, err := natsAdapter.StartEmbeddedJetStream("127.0.0.1", -1, t.TempDir())
	if err != nil {
		t.Fatalf("StartEmbeddedJetStream failed: %v", err)
	}
	defer srv.Close()

	pub, err := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL())
	if err != nil {
		t.Fatalf("NewStreamNATSPublisher failed: %v", err)
	}
	defer pub.Close()

	mesh := natsAdapter.NewClusterNATSMesh(pub.Conn())
	defer mesh.Close()

	ctx := context.Background()
	err = mesh.SaveClusterAssignment(ctx, domain.StreamAssignment{
		StreamID:      "cam01",
		NodeID:        "node-1",
		SourceURL:     "rtsp://admin:plaintext-pass@192.168.1.10:554/stream1",
		CredentialRef: &domain.CredentialRef{CredentialID: "cred_opaque_1"},
	})
	if err != nil {
		t.Fatalf("SaveClusterAssignment failed: %v", err)
	}

	items, err := mesh.ListClusterAssignments(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 assignment, got len=%d err=%v", len(items), err)
	}
	if strings.Contains(items[0].SourceURL, "plaintext-pass") {
		t.Fatalf("KV leaked plaintext password in SourceURL: %q", items[0].SourceURL)
	}
	if items[0].SourceID != "cam01" || items[0].AssignedNodeID != "node-1" {
		t.Fatalf("expected SourceID/AssignedNodeID populated, got %+v", items[0])
	}
	if items[0].CredentialRef == nil || items[0].CredentialRef.CredentialID != "cred_opaque_1" {
		t.Fatalf("expected CredentialRef preserved, got %+v", items[0].CredentialRef)
	}
}
