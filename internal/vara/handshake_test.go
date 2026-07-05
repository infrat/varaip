package vara_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"varaip/internal/vara"
	"varaip/test/fakevara"
)

func runConnectedClient(t *testing.T, m *fakevara.Modem, bw string) {
	t.Helper()
	cfg := baseConfig(m)
	cfg.ConnectTo = "SP9XYZ"
	cfg.Bandwidth = bw
	client, err := vara.New(cfg, newCapture())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)
	waitConnected(t, client)
}

func hasBWCommand(cmds []string) bool {
	return slices.ContainsFunc(cmds, func(c string) bool {
		return strings.HasPrefix(strings.ToUpper(c), "BW")
	})
}

func TestHandshakeOmitsBandwidthWhenEmpty(t *testing.T) {
	m, err := fakevara.Start(fakevara.Options{ConnectDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	runConnectedClient(t, m, "")

	if hasBWCommand(m.Commands()) {
		t.Fatalf("BW command was sent for VARA FM (empty bandwidth); commands: %v", m.Commands())
	}
}

func TestHandshakeSendsBandwidthVerbatimWhenSet(t *testing.T) {
	m, err := fakevara.Start(fakevara.Options{ConnectDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	runConnectedClient(t, m, "BW2300")

	if !slices.Contains(m.Commands(), "BW2300") {
		t.Fatalf("expected BW2300 in handshake; commands: %v", m.Commands())
	}
}
