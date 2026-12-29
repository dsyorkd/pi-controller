// Command etcdprobe prints, as JSON, what the agent's etcd check says about the
// K3s server whose network and files it shares. The three-server proof runs it in a
// container next to each K3s server (`docker run --network container:<k3s>
// --volumes-from <k3s>`), because those servers run without a pi-agent.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/dsyorkd/pi-controller/internal/agent"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := protojson.Marshal(agent.CheckEtcdHealth(ctx, agent.DefaultEtcdPaths()))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(out))
}
