package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/factory"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	home, _ := os.UserHomeDir()
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join(home, ".kube", "config"))
	if err != nil {
		panic(err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		panic(err)
	}
	reader := factory.Reader{Client: client, Namespace: "control-plane"}
	ws := os.Args[1]
	snap, err := reader.Current(context.Background(), ws)
	fmt.Printf("Current(%s): err=%v workspace=%q board=%+v squadNil=%v version=%s\n",
		ws, err, snap.Workspace, snap.Settings.Board, snap.Squad == nil, snap.Version)
	if snap.Squad != nil {
		fmt.Printf("  squad stages: %d leader=%q\n", len(snap.Squad.Stages), snap.Squad.Leader)
	}
	index, err := boardroute.Load(context.Background(), "github", []string{ws}, reader)
	fmt.Printf("Load: err=%v\n", err)
	entry, ok := index.Lookup("github", "1")
	fmt.Printf("Lookup(github,1): ok=%v workspace=%q squadNil=%v failure=%q\n", ok, entry.Workspace, entry.Squad == nil, entry.FailureColumn)
}
