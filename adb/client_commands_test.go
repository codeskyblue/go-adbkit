package adb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

type blockingConnector struct{}

func (blockingConnector) ConnectionContext(ctx context.Context) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func newHostCommandTestClient(command, payload string) *TestClient {
	req := []byte(fmt.Sprintf("%04x%s", len(command), command))
	resp := []byte(fmt.Sprintf("OKAY%04x%s", len(payload), payload))
	conn := newMockConn([]Packet{
		{IsRequest: true, Data: req},
		{IsRequest: false, Data: resp},
	})
	return &TestClient{
		Client: NewClientWithConnector(&mockConnector{conn: conn}),
		Conn:   conn,
	}
}

func TestConnectContext(t *testing.T) {
	client := newHostCommandTestClient("host:connect:192.168.1.100:5555", "ok")

	got, err := client.ConnectContext(context.Background(), "192.168.1.100")
	if err != nil {
		t.Fatalf("ConnectContext() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
	if got != "ok" {
		t.Fatalf("ConnectContext() = %q, want %q", got, "ok")
	}
}

func TestDisconnectContext(t *testing.T) {
	client := newHostCommandTestClient("host:disconnect:192.168.1.100:5555", "ok")

	got, err := client.DisconnectContext(context.Background(), "192.168.1.100")
	if err != nil {
		t.Fatalf("DisconnectContext() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
	if got != "ok" {
		t.Fatalf("DisconnectContext() = %q, want %q", got, "ok")
	}
}

func TestConnectContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := NewClientWithConnector(blockingConnector{})
	_, err := client.ConnectContext(ctx, "192.168.1.100")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ConnectContext() error = %v, want %v", err, context.Canceled)
	}
}

func TestDisconnectContextDeadlineExceeded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	client := NewClientWithConnector(blockingConnector{})
	_, err := client.DisconnectContext(ctx, "192.168.1.100")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DisconnectContext() error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestVersion(t *testing.T) {
	testdata := `
> 2025/12/30 13:43:07.000525656  length=16 from=0 to=15
 30 30 30 63 68 6f 73 74 3a 76 65 72 73 69 6f 6e  000chost:version
--
< 2025/12/30 13:43:07.000527987  length=12 from=0 to=11
 4f 4b 41 59 30 30 30 34 30 30 32 39              OKAY00040029
--`

	client := NewTestClient(testdata)
	got, err := client.Version()
	if err != nil {
		t.Fatalf("Version() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
	// Check return value matches response
	// "0029" as hex = 0x0029 = 41
	expectedVersion := 41
	if got != expectedVersion {
		t.Errorf("Version() = %v (0x%x), want %v (0x%x)", got, got, expectedVersion, expectedVersion)
	}
}

func TestListDevices(t *testing.T) {
	testdata := `
> 2025/12/30 14:58:36.000833574  length=16 from=0 to=15
 30 30 30 63 68 6f 73 74 3a 64 65 76 69 63 65 73  000chost:devices
--
< 2025/12/30 14:58:36.000834907  length=8 from=0 to=7
 4f 4b 41 59 30 30 30 30                          OKAY0000
--`
	client := NewTestClient(testdata)
	devices, err := client.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
	if len(devices) != 0 {
		t.Errorf("ListDevices() = %v, want empty list", devices)
	}
}

func TestListForwards(t *testing.T) {
	testdata := `
> 2025/12/30 20:32:09.000172082  length=21 from=0 to=20
 30 30 31 31 68 6f 73 74 3a 6c 69 73 74 2d 66 6f  0011host:list-fo
 72 77 61 72 64                                   rward
--
< 2025/12/30 20:32:09.000172633  length=4 from=0 to=3
 4f 4b 41 59                                      OKAY
--
< 2025/12/30 20:32:09.000173547  length=46 from=4 to=49
 30 30 32 61 52 46 43 54 38 30 41 53 58 58 50 20  002aRFCT80ASXXP
 74 63 70 3a 38 38 39 39 20 6c 6f 63 61 6c 61 62  tcp:8899 localab
 73 74 72 61 63 74 3a 73 63 72 63 70 79 0a        stract:scrcpy.
--`

	client := NewTestClient(testdata)
	forwards, err := client.ListForwards()
	if err != nil {
		t.Fatalf("ListForwards() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}

	// Check return values match response
	if len(forwards) != 1 {
		t.Fatalf("ListForwards() returned %d entries, want 1", len(forwards))
	}

	entry := forwards[0]
	if entry.Serial != "RFCT80ASXXP" {
		t.Errorf("Serial = %v, want %v", entry.Serial, "RFCT80ASXXP")
	}
	if entry.Local != "tcp:8899" {
		t.Errorf("Local = %v, want %v", entry.Local, "tcp:8899")
	}
	if entry.Remote != "localabstract:scrcpy" {
		t.Errorf("Remote = %v, want %v", entry.Remote, "localabstract:scrcpy")
	}
}

func TestListForwardsEmpty(t *testing.T) {
	testdata := `
> 2025/12/30 20:32:09.000172082  length=21 from=0 to=20
 30 30 31 31 68 6f 73 74 3a 6c 69 73 74 2d 66 6f  0011host:list-fo
 72 77 61 72 64                                   rward
--
< 2025/12/30 20:32:09.000172633  length=4 from=0 to=3
 4f 4b 41 59                                      OKAY
--
< 2025/12/30 20:32:09.000173547  length=4 from=4 to=7
 30 30 30 30                                      0000
--`

	client := NewTestClient(testdata)
	forwards, err := client.ListForwards()
	if err != nil {
		t.Fatalf("ListForwards() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}

	if len(forwards) != 0 {
		t.Errorf("ListForwards() = %v, want empty list", forwards)
	}
}

func TestDeviceFeatures(t *testing.T) {
	// testdata for features command (sent to host, no transport needed)
	testdata := `
> 2025/12/30 21:47:32.000729264  length=17 from=0 to=16
 30 30 30 64 68 6f 73 74 3a 66 65 61 74 75 72 65  000dhost:feature
 73                                               s
--
< 2025/12/30 21:47:32.000729605  length=92 from=0 to=91
 4f 4b 41 59 30 30 35 34 61 62 62 5f 65 78 65 63  OKAY0054abb_exec
 2c 66 69 78 65 64 5f 70 75 73 68 5f 73 79 6d 6c  ,fixed_push_syml
 69 6e 6b 5f 74 69 6d 65 73 74 61 6d 70 2c 61 62  ink_timestamp,ab
 62 2c 73 74 61 74 5f 76 32 2c 61 70 65 78 2c 73  b,stat_v2,apex,s
 68 65 6c 6c 5f 76 32 2c 66 69 78 65 64 5f 70 75  hell_v2,fixed_pu
 73 68 5f 6d 6b 64 69 72 2c 63 6d 64              sh_mkdir,cmd
--`

	client := NewTestClient(testdata)

	features, err := client.Features()
	if err != nil {
		t.Fatalf("Features() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}

	// Expected features from the testdata
	expectedFeatures := []string{
		"abb_exec",
		"fixed_push_symlink_timestamp",
		"abb",
		"stat_v2",
		"apex",
		"shell_v2",
		"fixed_push_mkdir",
		"cmd",
	}

	if len(features) != len(expectedFeatures) {
		t.Errorf("Features() returned %d items, want %d", len(features), len(expectedFeatures))
	}

	for i, got := range features {
		if i >= len(expectedFeatures) {
			break
		}
		if got != expectedFeatures[i] {
			t.Errorf("Features()[%d] = %v, want %v", i, got, expectedFeatures[i])
		}
	}
}

func TestKillServer(t *testing.T) {
	// testdata for kill command
	testdata := `
> 2025/12/30 22:12:46.000207484  length=13 from=0 to=12
 30 30 30 39 68 6f 73 74 3a 6b 69 6c 6c           0009host:kill
--
< 2025/12/30 22:12:46.000208366  length=4 from=0 to=3
 4f 4b 41 59                                      OKAY
--`

	client := NewTestClient(testdata)

	killed, err := client.KillServer()
	if err != nil {
		t.Fatalf("KillServer() error = %v", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}

	// Kill returns true if the response has empty payload
	if !killed {
		t.Errorf("KillServer() = %v, want true", killed)
	}
}

func TestSendHostCommandContextDeadlineCoversRead(t *testing.T) {
	addr := startFakeADBServer(t, func(conn net.Conn) {
		if _, err := readADBMessage(conn); err != nil {
			return
		}
		// Never reply: the status read must be bounded by the context.
		_, _ = io.Copy(io.Discard, conn)
	})

	client := NewClientWithConnector(dialConnector{addr: addr})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := callWithGuard(t, 3*time.Second, func() ([]byte, error) {
		return client.SendHostCommandContext(ctx, "host:devices")
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SendHostCommandContext() error = %v, want %v", err, context.DeadlineExceeded)
	}
}
