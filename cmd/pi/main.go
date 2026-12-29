// Command pi is the single binary for every node. Whether this node also serves
// the API and UI is a setting: --serve (or --serve=false), then PI_SERVE, then
// `serve:` in the config file. The older --role, PI_ROLE and `role:` still work.
// There is no default, so a machine never starts serving by accident.
package main

import (
	"fmt"
	"os"
	"strconv"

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
		serve      bool
		configFile string
		logLevel   string
		logFormat  string
		server     string
		nodeID     string
	)

	root := &cobra.Command{
		Use:   "pi",
		Short: "Pi - control plane and node agent in one binary",
		Long: `Every machine runs the same binary and is a node. Whether this node also serves
the API and UI is a setting: --serve, or --serve=false (or PI_SERVE, or "serve:"
in the config file). The older --role, PI_ROLE and "role:" still work.

  pi --serve                  run the node agent and serve the API and UI
  pi --serve=false            run only the node agent on this machine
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
			var flagServe *bool
			if cmd.Flags().Changed("serve") {
				flagServe = &serve
			}
			serving, note, err := resolveServe(flagServe, role, os.Getenv("PI_SERVE"), os.Getenv("PI_ROLE"), configFile)
			if err != nil {
				return err
			}
			if note != "" {
				fmt.Fprintln(os.Stderr, "Note:", note)
			}
			switch {
			case serving:
				return controller.Run(controller.Options{ConfigFile: configFile, LogLevel: logLevel, LogFormat: logFormat}, cmd, args)
			default:
				return agentcmd.Run(agentcmd.Options{ConfigFile: configFile, LogLevel: logLevel, LogFormat: logFormat, ServerAddress: server, NodeID: nodeID}, cmd, args)
			}
		},
	}
	root.Flags().BoolVar(&serve, "serve", false, "serve the API and UI from this node (--serve=false: run only the node agent)")
	root.Flags().StringVar(&role, "role", "", `older spelling of --serve: "control-plane" serves, "client" does not`)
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
		caCommand(),
		agentcmd.NewCICheckCommand(),
		agentcmd.NewBootConfigCommand(),
		agentcmd.NewInstallServerCommand(),
		fleetCommand(),
		agentcmd.NewMaintenanceCommand(),
		agentcmd.NewUpgradeCommand(),
		agentcmd.NewUninstallCommand(),
		controller.NewMigrateCommand(),
		controller.NewSecretsCommand(),
		controller.NewDBCommand(),
		controller.NewUpdateCommand(),
	)
	return root
}

// caCommand is `ca`: trusting the fleet CA on this node, and replacing the root on a controller.
func caCommand() *cobra.Command {
	ca := agentcmd.NewCACommand()
	ca.AddCommand(controller.NewReplaceCommand())
	return ca
}

// fleetCommand is `fleet`, with the commands that need the controller's own
// config and database added to the ones for taking part in a fleet.
func fleetCommand() *cobra.Command {
	fleet := agentcmd.NewFleetCommand()
	fleet.AddCommand(controller.NewRecoverCommand())
	fleet.AddCommand(controller.NewSecretCommand())
	fleet.AddCommand(controller.NewHoldersCommand())
	fleet.AddCommand(controller.NewKeysCommand())
	fleet.AddCommand(controller.NewPinsCommand())
	fleet.AddCommand(controller.NewRemoveCommand())
	return fleet
}

// resolveServe says whether this node serves the API and UI. Each source can
// say it with serve or with the older role; the first source that says anything
// wins, in this order: flags, environment (PI_SERVE, PI_ROLE), config file. It
// fails when none is set. The note is non-empty when the answer came from the
// older role setting.
func resolveServe(flagServe *bool, flagRole, envServe, envRole, configFile string) (serve bool, note string, err error) {
	fromRole := func(role string) (bool, string, error) {
		if !config.ValidRole(role) {
			return false, "", fmt.Errorf("unknown role %q: use %q or %q (or set serve instead)", role, config.RoleControlPlane, config.RoleClient)
		}
		want := "--serve"
		if role == config.RoleClient {
			want = "--serve=false"
		}
		return role == config.RoleControlPlane, fmt.Sprintf("role %q is the older spelling; use %s (serve: in the config file, PI_SERVE)", role, want), nil
	}
	if flagServe != nil {
		return *flagServe, "", nil
	}
	if flagRole != "" {
		return fromRole(flagRole)
	}
	if envServe != "" {
		v, perr := strconv.ParseBool(envServe)
		if perr != nil {
			return false, "", fmt.Errorf("PI_SERVE %q is not true or false", envServe)
		}
		return v, "", nil
	}
	if envRole != "" {
		return fromRole(envRole)
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		return false, "", fmt.Errorf("load config to find whether this node serves: %w", err)
	}
	if cfg.Serve != nil {
		return *cfg.Serve, "", nil
	}
	if cfg.Role != "" {
		return fromRole(cfg.Role)
	}
	return false, "", fmt.Errorf(`not set whether this node serves the API and UI: pass --serve or --serve=false, set PI_SERVE, or add "serve:" to the config file`)
}
