package forktoolbridge_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"testing"

	"go.uber.org/goleak"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const (
	// peerHelperEnv makes the test binary a bridge client of the socket
	// it names.
	peerHelperEnv = "FORKTOOLBRIDGE_TEST_PEER"
	// peerGateEnv makes the client wait for fd 3 to close between hello
	// and its next request.
	peerGateEnv = "FORKTOOLBRIDGE_TEST_GATE"
)

func TestMain(m *testing.M) {
	if path := os.Getenv(peerHelperEnv); path != "" {
		runPeer(path)
		return
	}
	goleak.VerifyTestMain(m, testutil.GoleakOptions...)
}

// runPeer sends hello and whoami, and prints each response line, or
// "closed" when the connection ends first.
func runPeer(path string) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		_, _ = fmt.Println("closed")
		return
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	exchange := func(id uint64, method forkclitool.Method, params any) bool {
		raw, _ := json.Marshal(params)
		line, _ := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: id, Method: method, Params: raw})
		_, _ = conn.Write(line)
		resp, err := r.ReadBytes('\n')
		if err != nil {
			_, _ = fmt.Println("closed")
			return false
		}
		_, _ = os.Stdout.Write(resp)
		return true
	}
	if !exchange(1, forkclitool.MethodHello, forkclitool.Hello{Versions: []string{forkclitool.Version}}) {
		return
	}
	if os.Getenv(peerGateEnv) != "" {
		_, _ = io.Copy(io.Discard, os.NewFile(3, "gate"))
	}
	exchange(2, forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version})
}
