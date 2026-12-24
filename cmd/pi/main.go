// Command pi is the single binary for both roles. The role decides what it
// runs: "control-plane" serves the API and manages the fleet, "client" runs the
// node agent. The role comes from --role, then PI_ROLE, then `role:` in the
// config file, and there is no default so a machine never becomes a control
// plane by accident.
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/cli/agentcmd"
	"github.com/dsyorkd/pi-controller/internal/cli/controller"
	"github.com/dsyorkd/pi-controller/internal/config"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	controller.SetBuildInfo(version, commit, date)
	agentcmd.SetBuildInfo(version, commit, date)
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	var (
		role       string
		configFile string
		logLevel   string
		logFormat  string
		server     string
		nodeID     string
	)

	root := &cobra.Command{
		Use:   "pi",
		Short: "Pi - control plane and node agent in one binary",
		Long: `Pi runs as the control plane or as a client node, chosen by --role (or PI_ROLE,
or "role:" in the config file).

  pi --role control-plane     serve the API and manage the fleet
  pi --role client            run the node agent on this machine
  pi join --controller URL    enroll this machine with a control plane
  pi boot-config --boot DIR   prepare a Pi SD card to join on first boot
  pi upgrade                  replace this node's binary without leaving its cluster
  pi uninstall                remove this node from its cluster and uninstall pi`,
		// Subcommands like migrate read their settings from the controller
		// package, so hand it the root flags before any command runs.
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			controller.SetOptions(controller.Options{ConfigFile: configFile, LogLevel: logLevel, LogFormat: logFormat})
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveRole(role, os.Getenv("PI_ROLE"), configFile)
			if err != nil {
				return err
			}
			switch resolved {
			case config.RoleControlPlane:
				return controller.Run(controller.Options{ConfigFile: configFile, LogLevel: logLevel, LogFormat: logFormat}, cmd, args)
			default:
				return agentcmd.Run(agentcmd.Options{ConfigFile: configFile, LogLevel: logLevel, LogFormat: logFormat, ServerAddress: server, NodeID: nodeID}, cmd, args)
			}
		},
	}
	root.Flags().StringVar(&role, "role", "", `what to run: "control-plane" or "client"`)
	root.PersistentFlags().StringVarP(&configFile, "config", "c", "", "config file path")
	root.PersistentFlags().StringVar(&logLevel, "log-level", "info", "log level (debug, info, warn, error)")
	root.PersistentFlags().StringVar(&logFormat, "log-format", "json", "log format (json, text)")
	root.Flags().StringVar(&server, "server", "", "control plane address (client role)")
	root.Flags().StringVar(&nodeID, "node-id", "", "unique node identifier (client role)")

	root.AddCommand(
		&cobra.Command{
			Use:   "version",
			Short: "Print version information",
			Run: func(cmd *cobra.Command, args []string) {
				fmt.Printf("Pi %s\nCommit: %s\nBuilt: %s\n", version, commit, date)
			},
		},
		agentcmd.NewJoinCommand(),
		agentcmd.NewDiscoverCommand(),
		agentcmd.NewCACommand(),
		agentcmd.NewBootConfigCommand(),
		agentcmd.NewInstallServerCommand(),
		fleetCommand(),
		agentcmd.NewMaintenanceCommand(),
		agentcmd.NewUpgradeCommand(),
		agentcmd.NewUninstallCommand(),
		controller.NewMigrateCommand(),
	)
	return root
}

// fleetCommand is `fleet`, with the commands that need the controller's own
// config and database added to the ones for taking part in a fleet.
func fleetCommand() *cobra.Command {
	fleet := agentcmd.NewFleetCommand()
	fleet.AddCommand(controller.NewRecoverCommand())
	fleet.AddCommand(controller.NewSecretCommand())
	return fleet
}

// resolveRole picks the role from the flag, then the environment, then the
// config file. It fails when none is set or the value is not a known role.
func resolveRole(flagRole, envRole, configFile string) (string, error) {
	role := flagRole
	if role == "" {
		role = envRole
	}
	if role == "" {
		cfg, err := config.Load(configFile)
		if err != nil {
			return "", fmt.Errorf("load config to find the role: %w", err)
		}
		role = cfg.Role
	}
	if role == "" {
		return "", fmt.Errorf(`no role set: pass --role control-plane|client, set PI_ROLE, or add "role:" to the config file`)
	}
	if !config.ValidRole(role) {
		return "", fmt.Errorf("unknown role %q: use %q or %q", role, config.RoleControlPlane, config.RoleClient)
	}
	return role, nil
}
