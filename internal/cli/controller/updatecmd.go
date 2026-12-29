package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/spf13/cobra"
)

// NewUpdateCommand builds `update`: planning and running a rolling update of a cluster (K3s and each node's packages)
// through the controller, and putting a cluster back when something went wrong. Everything goes through the controller's
// API with an admin sign-in, so the checks and the audit trail are the controller's.
func NewUpdateCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "update",
		Short: "Plan and run a rolling update of a cluster, and roll it back",
		Long: `Updates one cluster node by node: one planned rollout, the servers' quorum kept, a node drained
and restarted only when it needs it, a health check before the next node, and a stop when something looks wrong.
A restore point is saved on each node before it is changed.

  pi update plan <cluster>        show what would happen (changes nothing)
  pi update start <cluster>       begin the update
  pi update status [id]           show one update, or the list
  pi update pause|resume|abort <id>
  pi update skip <id>             leave the paused node as it is and go on
  pi update rollback <id> <node>  put one node back from its restore point
  pi update release <id> <node>   give up that node's rollback and let its restore point go
  pi update cluster-rollback ...  put the whole cluster back to the K3s it ran before a minor upgrade`,
	}
	root.AddCommand(
		newUpdatePlanCommand(false), newUpdatePlanCommand(true),
		newUpdateStatusCommand(),
		newUpdateIDCommand("pause", "Stop the update after the node it is on", "pause"),
		newUpdateIDCommand("resume", "Go on with a paused update after the cluster has been read again", "resume"),
		newUpdateIDCommand("abort", "End the update (nodes already changed keep their restore points)", "abort"),
		newUpdateIDCommand("skip", "Leave the paused node as it is and go on", "skip"),
		newUpdateNodeCommand("rollback", "Put one node back from its restore point", "rollback"),
		newUpdateNodeCommand("release", "Give up a node's rollback and let its restore point go", "release"),
		newClusterRollbackCommand(),
	)
	return root
}

func printJSON(w io.Writer, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(raw))
	return err
}

// updateRequest is the person's choices; it is the body of both the plan and the start request.
type updateRequest struct {
	Cluster        string `json:"cluster"`
	Scope          string `json:"scope,omitempty"`
	TargetK3s      string `json:"target_k3s,omitempty"`
	AllowMinorK3s  bool   `json:"allow_minor_k3s,omitempty"`
	AllowLowQuorum bool   `json:"allow_low_quorum,omitempty"`
}

func newUpdatePlanCommand(start bool) *cobra.Command {
	var f secretFlags
	var req updateRequest
	use, short := "plan <cluster>", "Show what an update would do, node by node (changes nothing)"
	if start {
		use, short = "start <cluster>", "Plan the update again from what the nodes report now, and begin it"
	}
	c := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Cluster = args[0]
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			path := "/api/v1/updates/plan"
			if start {
				path = "/api/v1/updates/rollouts"
			}
			var out any
			if err := a.do(cmd.Context(), http.MethodPost, path, req, &out); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), out)
		},
	}
	f.add(c)
	c.Flags().StringVar(&req.Scope, "scope", "", `"security" (default) or "all"`)
	c.Flags().StringVar(&req.TargetK3s, "k3s", "", "K3s version to move to")
	c.Flags().BoolVar(&req.AllowMinorK3s, "allow-minor-k3s", false, "allow a jump to the next K3s minor version (it can only be undone for the whole cluster, from a snapshot)")
	c.Flags().BoolVar(&req.AllowLowQuorum, "allow-low-quorum", false, "allow updating a cluster with fewer than three servers")
	return c
}

func newUpdateStatusCommand() *cobra.Command {
	var f secretFlags
	var active bool
	c := &cobra.Command{
		Use:   "status [id]",
		Short: "Show one update with the state of each node, or list the updates",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			path := "/api/v1/updates/rollouts"
			if len(args) == 1 {
				path += "/" + neturl.PathEscape(args[0])
			} else if active {
				path += "?active=true"
			}
			var out any
			if err := a.do(cmd.Context(), http.MethodGet, path, nil, &out); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), out)
		},
	}
	f.add(c)
	c.Flags().BoolVar(&active, "active", false, "when listing, leave out the updates that have ended")
	return c
}

func newUpdateIDCommand(name, short, action string) *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   name + " <id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/updates/rollouts/"+neturl.PathEscape(args[0])+"/"+action, nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: asked. \"pi update status %s\" shows where it is.\n", name, args[0])
			return nil
		},
	}
	f.add(c)
	return c
}

func newUpdateNodeCommand(name, short, action string) *cobra.Command {
	var f secretFlags
	var confirm bool
	c := &cobra.Command{
		Use:   name + " <id> <node>",
		Short: short,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"node": args[1], "confirm": confirm}
			if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/updates/rollouts/"+neturl.PathEscape(args[0])+"/"+action, body, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s %s: asked. \"pi update status %s\" shows where it is.\n", name, args[1], args[0])
			return nil
		},
	}
	f.add(c)
	if action == "rollback" {
		c.Flags().BoolVar(&confirm, "confirm", false, "say yes to what the node's restore point holds when the controller asks")
	}
	return c
}

// clusterRollbackPlan is the part of the controller's answer a person needs to read before confirming.
type clusterRollbackPlan struct {
	Cluster       string   `json:"cluster"`
	Restore       string   `json:"restore"`
	SnapshotUnix  int64    `json:"snapshot_unix"`
	SnapshotTime  string   `json:"snapshot_time"`
	AgeSeconds    int64    `json:"age_seconds"`
	TypeToConfirm string   `json:"type_to_confirm"`
	Version       string   `json:"version"`
	Servers       []string `json:"servers"`
	Workers       []string `json:"workers"`
	Resuming      bool     `json:"resuming"`
	Warnings      []string `json:"warnings"`
}

func printClusterRollbackPlan(w io.Writer, p clusterRollbackPlan) {
	fmt.Fprintf(w, "Putting cluster %s back to K3s %s\n", p.Cluster, p.Version)
	fmt.Fprintf(w, "  Snapshot taken: %s (%d seconds ago)\n", p.SnapshotTime, p.AgeSeconds)
	fmt.Fprintf(w, "  Restored on:    %s\n", p.Restore)
	fmt.Fprintf(w, "  Servers:        %s\n", strings.Join(p.Servers, ", "))
	fmt.Fprintf(w, "  Workers:        %s\n", strings.Join(p.Workers, ", "))
	if p.Resuming {
		fmt.Fprintln(w, "  A rollback was started and stopped partway: this finishes it.")
	}
	for _, warn := range p.Warnings {
		fmt.Fprintf(w, "  ! %s\n", warn)
	}
}

func newClusterRollbackCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "cluster-rollback",
		Short: "Put the whole cluster back to the K3s it ran before a minor upgrade",
		Long: `A minor K3s upgrade cannot be undone node by node, because the cluster's data was changed. Putting
the cluster back restores the snapshot taken before the upgrade on every server. Everything done in the cluster
since that snapshot is LOST, and the cluster's API is down while it happens. The data it replaces is kept on the
servers. If it stops partway it waits for you; it never carries on by itself.

  pi update cluster-rollback plan <id>     show the snapshot, what is lost, and what to type (changes nothing)
  pi update cluster-rollback start <id>    ask for the confirmation and begin
  pi update cluster-rollback cancel <id>   stop one that has not moved any data yet`,
	}
	root.AddCommand(newClusterRollbackPlanCommand(), newClusterRollbackStartCommand(), newClusterRollbackCancelCommand())
	return root
}

func fetchClusterRollbackPlan(ctx context.Context, a *secretAPI, id string) (clusterRollbackPlan, error) {
	var p clusterRollbackPlan
	err := a.do(ctx, http.MethodGet, "/api/v1/updates/rollouts/"+neturl.PathEscape(id)+"/cluster-rollback", nil, &p)
	return p, err
}

func newClusterRollbackPlanCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   "plan <id>",
		Short: "Show what putting the cluster back would lose (changes nothing)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			p, err := fetchClusterRollbackPlan(cmd.Context(), a, args[0])
			if err != nil {
				return err
			}
			printClusterRollbackPlan(cmd.OutOrStdout(), p)
			fmt.Fprintf(cmd.OutOrStdout(), "To go ahead: pi update cluster-rollback start %s\n", args[0])
			return nil
		},
	}
	f.add(c)
	return c
}

// askClusterName reads the confirmation from the person: the cluster's name.
func askClusterName(in io.Reader, out io.Writer, p clusterRollbackPlan) (string, error) {
	fmt.Fprintf(out, "Type the cluster's name (%s) to confirm that everything since %s is lost: ", p.TypeToConfirm, p.SnapshotTime)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no confirmation given; nothing was changed")
	}
	return strings.TrimSpace(line), nil
}

func newClusterRollbackStartCommand() *cobra.Command {
	var f secretFlags
	var typed string
	c := &cobra.Command{
		Use:   "start <id>",
		Short: "Put the whole cluster back (asks you to type the cluster's name)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			p, err := fetchClusterRollbackPlan(cmd.Context(), a, args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			printClusterRollbackPlan(out, p)
			if typed == "" {
				if typed, err = askClusterName(cmd.InOrStdin(), out, p); err != nil {
					return err
				}
			}
			// The name the person typed is checked here and again by the controller, which also compares the snapshot time.
			if typed != p.TypeToConfirm {
				return fmt.Errorf("%q is not the cluster's name; nothing was changed", typed)
			}
			body := map[string]any{"cluster": typed, "snapshot_unix": p.SnapshotUnix}
			if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/updates/rollouts/"+neturl.PathEscape(args[0])+"/cluster-rollback", body, nil); err != nil {
				return err
			}
			fmt.Fprintf(out, "Started. \"pi update status %s\" shows where it is.\n", args[0])
			return nil
		},
	}
	f.add(c)
	c.Flags().StringVar(&typed, "cluster", "", "the cluster's name, to confirm without being asked (scripts)")
	return c
}

func newClusterRollbackCancelCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Stop a cluster rollback that has not moved any data yet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/updates/rollouts/"+neturl.PathEscape(args[0])+"/cluster-rollback/cancel", nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cancel asked. \"pi update status %s\" shows where it is.\n", args[0])
			return nil
		},
	}
	f.add(c)
	return c
}
