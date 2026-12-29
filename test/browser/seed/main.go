// Command seed gives the browser test a cluster to update. It writes one cluster row, built from the kubeconfig of a real
// K3s the test started, into the controller's database and puts the joined node in it as the cluster's one server. It
// is test tooling only: nothing ships it.
package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"os"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func run() error {
	dbPath := flag.String("db", "", "the controller's database file")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig of the real K3s")
	endpoint := flag.String("endpoint", "", "the cluster's API endpoint, e.g. https://127.0.0.1:6443")
	node := flag.String("node", "", "name of the joined node that becomes the cluster's server")
	name := flag.String("name", "browser-cluster", "name of the cluster")
	flag.Parse()
	if *dbPath == "" || *kubeconfig == "" || *node == "" {
		return fmt.Errorf("-db, -kubeconfig and -node are required")
	}
	raw, err := os.ReadFile(*kubeconfig)
	if err != nil {
		return fmt.Errorf("read kubeconfig: %w", err)
	}
	db, err := storage.New(&storage.Config{Path: *dbPath, MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	return seedCluster(db, *name, *endpoint, *node, raw)
}

// seedCluster writes the cluster row and puts the joined node in it as its server.
func seedCluster(db *storage.Database, clusterName, endpoint, node string, kubeconfig []byte) error {
	cluster := &models.Cluster{Name: clusterName, Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString(kubeconfig), MasterEndpoint: endpoint}
	if err := db.DB().Create(cluster).Error; err != nil {
		return fmt.Errorf("create cluster: %w", err)
	}
	res := db.DB().Model(&models.Node{}).Where("name = ?", node).Updates(map[string]any{
		"cluster_id": cluster.ID, "role": models.NodeRoleMaster, "status": models.NodeStatusReady, "node_name": node,
	})
	if res.Error != nil {
		return fmt.Errorf("put the node in the cluster: %w", res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("node %q not found (rows changed: %d)", node, res.RowsAffected)
	}
	return nil
}
