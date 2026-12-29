package migrations

import (
	"log"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// getAllMigrations returns all migration definitions in chronological order
func getAllMigrations() []MigrationDefinition {
	return []MigrationDefinition{
		{
			ID:          "20241201000001",
			Description: "Create clusters table",
			Up:          createClustersTable,
			Down:        dropClustersTable,
		},
		{
			ID:          "20241201000002",
			Description: "Create nodes table",
			Up:          createNodesTable,
			Down:        dropNodesTable,
		},
		{
			ID:          "20241201000003",
			Description: "Create gpio_devices table",
			Up:          createGPIODevicesTable,
			Down:        dropGPIODevicesTable,
		},
		{
			ID:          "20241201000004",
			Description: "Create gpio_readings table",
			Up:          createGPIOReadingsTable,
			Down:        dropGPIOReadingsTable,
		},
		{
			ID:          "20241201000005",
			Description: "Add indexes for performance optimization",
			Up:          addPerformanceIndexes,
			Down:        dropPerformanceIndexes,
		},
		{
			ID:          "20241201000006",
			Description: "Create users table",
			Up:          createUsersTable,
			Down:        dropUsersTable,
		},
		{
			ID:          "20241201000007",
			Description: "Create join_tokens table and add nodes.agent_token",
			Up:          createJoinTokens,
			Down:        dropJoinTokens,
		},
		{
			ID:          "20241201000008",
			Description: "Add clusters.node_token and clusters.status_message",
			Up:          addClusterK3sColumns,
			Down:        dropClusterK3sColumns,
		},
		{
			ID:          "20261214000001",
			Description: "Drop the partial index that made every GPIO reading insert fail",
			Up:          dropRecentReadingsIndex,
			Down:        keepRecentReadingsIndexDropped,
		},
		{
			ID:          "20261215000001",
			Description: "Add clusters.ha for multi-server clusters",
			Up: func(db *gorm.DB) error {
				return db.Exec("ALTER TABLE clusters ADD COLUMN ha BOOLEAN NOT NULL DEFAULT 0").Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("ALTER TABLE clusters DROP COLUMN ha").Error },
		},
		{
			ID:          "20261215000002",
			Description: "Create join_requests table for approve-in-UI enrollment",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				CREATE TABLE IF NOT EXISTS join_requests (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					poll_hash TEXT NOT NULL,
					code TEXT NOT NULL,
					status TEXT NOT NULL DEFAULT 'pending',
					name TEXT NOT NULL,
					ip_address TEXT,
					mac_address TEXT NOT NULL,
					architecture TEXT,
					model TEXT,
					serial_number TEXT,
					cpu_cores INTEGER,
					memory INTEGER,
					remote_addr TEXT,
					expires_at DATETIME NOT NULL,
					node_id INTEGER,
					agent_token TEXT,
					delivered BOOLEAN NOT NULL DEFAULT 0,
					created_at DATETIME
				);
				CREATE UNIQUE INDEX IF NOT EXISTS idx_join_requests_poll_hash ON join_requests(poll_hash);
				`).Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("DROP TABLE IF EXISTS join_requests").Error },
		},
		{
			ID:          "20261220000001",
			Description: "Add node agent heartbeat, upgrade mode and K3s cleanup columns",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE nodes ADD COLUMN agent_seen_at DATETIME;
				ALTER TABLE nodes ADD COLUMN maintenance_until DATETIME;
				ALTER TABLE nodes ADD COLUMN agent_state TEXT;
				ALTER TABLE nodes ADD COLUMN k3s_cleanup_pending BOOLEAN NOT NULL DEFAULT 0;
				`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE nodes DROP COLUMN k3s_cleanup_pending;
				ALTER TABLE nodes DROP COLUMN agent_state;
				ALTER TABLE nodes DROP COLUMN maintenance_until;
				ALTER TABLE nodes DROP COLUMN agent_seen_at;
				`).Error
			},
		},
		{
			ID:          "20261221000001",
			Description: "Add clusters.network and clusters.planned_nodes for optional networking and node assignment",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE clusters ADD COLUMN network TEXT;
				ALTER TABLE clusters ADD COLUMN planned_nodes TEXT;
				`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE clusters DROP COLUMN planned_nodes;
				ALTER TABLE clusters DROP COLUMN network;
				`).Error
			},
		},
		{
			ID:          "20261220000002",
			Description: "Create settings table for controller-wide settings",
			Up: func(db *gorm.DB) error {
				return db.Exec("CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT)").Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("DROP TABLE IF EXISTS settings").Error },
		},
		{
			ID:          "20261220000003",
			Description: "Create network_objects table for the network canvas",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				CREATE TABLE IF NOT EXISTS network_objects (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					kind TEXT NOT NULL,
					name TEXT NOT NULL,
					x REAL, y REAL, w REAL, h REAL,
					parent_id INTEGER,
					links TEXT,
					config TEXT,
					proposed BOOLEAN NOT NULL DEFAULT 1,
					created_at DATETIME,
					updated_at DATETIME
				);
				CREATE INDEX IF NOT EXISTS idx_network_objects_kind ON network_objects(kind);
				`).Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("DROP TABLE IF EXISTS network_objects").Error },
		},
		{
			ID:          "20261224000001",
			Description: "Add users.token_version so logout and password changes can end sessions",
			Up: func(db *gorm.DB) error {
				return db.Exec("ALTER TABLE users ADD COLUMN token_version INTEGER NOT NULL DEFAULT 0").Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("ALTER TABLE users DROP COLUMN token_version").Error },
		},
		{
			ID:          "20261224000002",
			Description: "Join tokens can allow replacing a known node; join requests carry the agent certificate fingerprint",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE join_tokens ADD COLUMN allow_replace BOOLEAN NOT NULL DEFAULT 0;
				ALTER TABLE join_requests ADD COLUMN agent_cert_fingerprint TEXT;
				`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
				ALTER TABLE join_requests DROP COLUMN agent_cert_fingerprint;
				ALTER TABLE join_tokens DROP COLUMN allow_replace;
				`).Error
			},
		},
		{
			ID:          "20261224000003",
			Description: "Store node MAC addresses in one spelling",
			Up:          canonicalizeNodeMACs,
			Down:        func(db *gorm.DB) error { return nil },
		},
		{
			ID:          "20261224000004",
			Description: "Nodes can be marked TLS-only when replaced",
			Up: func(db *gorm.DB) error {
				return db.Exec("ALTER TABLE nodes ADD COLUMN tls_only BOOLEAN NOT NULL DEFAULT 0").Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("ALTER TABLE nodes DROP COLUMN tls_only").Error },
		},
		{
			ID:          "20261224000010",
			Description: "Create node_actions, the audit trail of changes made to nodes' systems",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				CREATE TABLE IF NOT EXISTS node_actions (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					created_at DATETIME,
					actor TEXT,
					node_id INTEGER NOT NULL,
					node_name TEXT,
					area TEXT,
					action TEXT,
					target TEXT,
					result TEXT NOT NULL DEFAULT 'started',
					detail TEXT
				);
				CREATE INDEX IF NOT EXISTS idx_node_actions_node_id ON node_actions(node_id);
				`).Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("DROP TABLE IF EXISTS node_actions").Error },
		},
		{
			ID:          "20261224000040",
			Description: "Create sessions, so refresh tokens rotate and one sign-in can end without ending the others",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				CREATE TABLE IF NOT EXISTS sessions (
					id TEXT PRIMARY KEY,
					username TEXT NOT NULL,
					current_jti TEXT NOT NULL,
					prev_jti TEXT,
					prev_until DATETIME,
					created_at DATETIME,
					last_used_at DATETIME,
					expires_at DATETIME NOT NULL,
					revoked_at DATETIME
				);
				CREATE INDEX IF NOT EXISTS idx_sessions_username ON sessions(username);
				`).Error
			},
			Down: func(db *gorm.DB) error { return db.Exec("DROP TABLE IF EXISTS sessions").Error },
		},
		{
			ID:          "20261229000001",
			Description: "Create rollouts, so a rolling cluster update survives a restart and a node is in at most one at a time",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
				CREATE TABLE IF NOT EXISTS rollouts (
					id TEXT PRIMARY KEY,
					cluster TEXT NOT NULL,
					status TEXT NOT NULL,
					body TEXT NOT NULL,
					created_at DATETIME,
					updated_at DATETIME
				);
				CREATE TABLE IF NOT EXISTS rollout_nodes (
					rollout_id TEXT NOT NULL,
					node TEXT NOT NULL,
					active INTEGER NOT NULL DEFAULT 1,
					PRIMARY KEY (rollout_id, node)
				);
				CREATE UNIQUE INDEX IF NOT EXISTS idx_rollout_nodes_one_active ON rollout_nodes(node) WHERE active = 1;
				`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec("DROP TABLE IF EXISTS rollout_nodes; DROP TABLE IF EXISTS rollouts;").Error
			},
		},
	}
}

// dropRecentReadingsIndex removes idx_gpio_readings_recent. Its WHERE clause
// calls datetime('now'), which SQLite rejects when a row is inserted. The other
// gpio_readings indexes already cover queries by time.
func dropRecentReadingsIndex(db *gorm.DB) error {
	return db.Exec("DROP INDEX IF EXISTS idx_gpio_readings_recent").Error
}

// keepRecentReadingsIndexDropped is the rollback: recreating the index would
// break inserts again.
func keepRecentReadingsIndexDropped(*gorm.DB) error { return nil }

// createClustersTable creates the clusters table
func createClustersTable(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS clusters (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		description TEXT,
		status TEXT DEFAULT 'pending' NOT NULL,
		version TEXT,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		deleted_at DATETIME,
		kube_config TEXT,
		master_endpoint TEXT
	);
	
	CREATE UNIQUE INDEX IF NOT EXISTS idx_clusters_name ON clusters(name);
	CREATE INDEX IF NOT EXISTS idx_clusters_deleted_at ON clusters(deleted_at);
	CREATE INDEX IF NOT EXISTS idx_clusters_status ON clusters(status);
	`

	return db.Exec(sql).Error
}

// dropClustersTable drops the clusters table
func dropClustersTable(db *gorm.DB) error {
	sql := `
	DROP INDEX IF EXISTS idx_clusters_status;
	DROP INDEX IF EXISTS idx_clusters_deleted_at;
	DROP INDEX IF EXISTS idx_clusters_name;
	DROP TABLE IF EXISTS clusters;
	`

	return db.Exec(sql).Error
}

// createNodesTable creates the nodes table
func createNodesTable(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS nodes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		ip_address TEXT NOT NULL,
		mac_address TEXT UNIQUE,
		status TEXT DEFAULT 'discovered' NOT NULL,
		role TEXT DEFAULT 'worker' NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		deleted_at DATETIME,
		architecture TEXT,
		model TEXT,
		serial_number TEXT,
		cpu_cores INTEGER,
		memory INTEGER,
		cluster_id INTEGER,
		kube_version TEXT,
		node_name TEXT,
		os_version TEXT,
		kernel_version TEXT,
		last_seen DATETIME,
		FOREIGN KEY (cluster_id) REFERENCES clusters(id) ON DELETE SET NULL
	);
	
	CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_name ON nodes(name);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_mac_address ON nodes(mac_address);
	CREATE INDEX IF NOT EXISTS idx_nodes_deleted_at ON nodes(deleted_at);
	CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes(status);
	CREATE INDEX IF NOT EXISTS idx_nodes_cluster_id ON nodes(cluster_id);
	CREATE INDEX IF NOT EXISTS idx_nodes_ip_address ON nodes(ip_address);
	CREATE INDEX IF NOT EXISTS idx_nodes_last_seen ON nodes(last_seen);
	`

	return db.Exec(sql).Error
}

// dropNodesTable drops the nodes table
func dropNodesTable(db *gorm.DB) error {
	sql := `
	DROP INDEX IF EXISTS idx_nodes_last_seen;
	DROP INDEX IF EXISTS idx_nodes_ip_address;
	DROP INDEX IF EXISTS idx_nodes_cluster_id;
	DROP INDEX IF EXISTS idx_nodes_status;
	DROP INDEX IF EXISTS idx_nodes_deleted_at;
	DROP INDEX IF EXISTS idx_nodes_mac_address;
	DROP INDEX IF EXISTS idx_nodes_name;
	DROP TABLE IF EXISTS nodes;
	`

	return db.Exec(sql).Error
}

// createGPIODevicesTable creates the gpio_devices table
func createGPIODevicesTable(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS gpio_devices (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		description TEXT,
		pin_number INTEGER NOT NULL,
		direction TEXT DEFAULT 'input' NOT NULL,
		pull_mode TEXT DEFAULT 'none' NOT NULL,
		value INTEGER DEFAULT 0 NOT NULL,
		device_type TEXT DEFAULT 'digital' NOT NULL,
		status TEXT DEFAULT 'active' NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		deleted_at DATETIME,
		node_id INTEGER NOT NULL,
		-- GPIO Config embedded fields
		frequency INTEGER,
		duty_cycle INTEGER,
		spi_mode INTEGER,
		spi_bits INTEGER,
		spi_speed INTEGER,
		spi_channel INTEGER,
		i2c_address INTEGER,
		i2c_bus INTEGER,
		sample_rate INTEGER,
		FOREIGN KEY (node_id) REFERENCES nodes(id) ON DELETE CASCADE
	);
	
	CREATE INDEX IF NOT EXISTS idx_gpio_devices_node_id ON gpio_devices(node_id);
	CREATE INDEX IF NOT EXISTS idx_gpio_devices_pin_number ON gpio_devices(pin_number);
	CREATE INDEX IF NOT EXISTS idx_gpio_devices_status ON gpio_devices(status);
	CREATE INDEX IF NOT EXISTS idx_gpio_devices_deleted_at ON gpio_devices(deleted_at);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_gpio_devices_node_pin ON gpio_devices(node_id, pin_number) WHERE deleted_at IS NULL;
	`

	return db.Exec(sql).Error
}

// dropGPIODevicesTable drops the gpio_devices table
func dropGPIODevicesTable(db *gorm.DB) error {
	sql := `
	DROP INDEX IF EXISTS idx_gpio_devices_node_pin;
	DROP INDEX IF EXISTS idx_gpio_devices_deleted_at;
	DROP INDEX IF EXISTS idx_gpio_devices_status;
	DROP INDEX IF EXISTS idx_gpio_devices_pin_number;
	DROP INDEX IF EXISTS idx_gpio_devices_node_id;
	DROP TABLE IF EXISTS gpio_devices;
	`

	return db.Exec(sql).Error
}

// createGPIOReadingsTable creates the gpio_readings table
func createGPIOReadingsTable(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS gpio_readings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		device_id INTEGER NOT NULL,
		value REAL NOT NULL,
		timestamp DATETIME NOT NULL,
		FOREIGN KEY (device_id) REFERENCES gpio_devices(id) ON DELETE CASCADE
	);
	
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_device_id ON gpio_readings(device_id);
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_timestamp ON gpio_readings(timestamp);
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_device_timestamp ON gpio_readings(device_id, timestamp);
	`

	return db.Exec(sql).Error
}

// dropGPIOReadingsTable drops the gpio_readings table
func dropGPIOReadingsTable(db *gorm.DB) error {
	sql := `
	DROP INDEX IF EXISTS idx_gpio_readings_device_timestamp;
	DROP INDEX IF EXISTS idx_gpio_readings_timestamp;
	DROP INDEX IF EXISTS idx_gpio_readings_device_id;
	DROP TABLE IF EXISTS gpio_readings;
	`

	return db.Exec(sql).Error
}

// addPerformanceIndexes adds additional indexes for performance optimization
func addPerformanceIndexes(db *gorm.DB) error {
	sql := `
	-- Composite indexes for common queries
	CREATE INDEX IF NOT EXISTS idx_nodes_cluster_status ON nodes(cluster_id, status) WHERE deleted_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_gpio_devices_node_status ON gpio_devices(node_id, status) WHERE deleted_at IS NULL;
	
	-- Indexes for time-series queries
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_timestamp_desc ON gpio_readings(timestamp DESC);
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_device_time_desc ON gpio_readings(device_id, timestamp DESC);
	
	-- Index for active clusters with ready nodes
	CREATE INDEX IF NOT EXISTS idx_clusters_active ON clusters(status) WHERE status = 'active' AND deleted_at IS NULL;
	
	-- Index for recent readings (last 24 hours pattern)
	CREATE INDEX IF NOT EXISTS idx_gpio_readings_recent ON gpio_readings(timestamp) WHERE timestamp > datetime('now', '-1 day');
	`

	return db.Exec(sql).Error
}

// dropPerformanceIndexes removes the performance optimization indexes
func dropPerformanceIndexes(db *gorm.DB) error {
	sql := `
	DROP INDEX IF EXISTS idx_gpio_readings_recent;
	DROP INDEX IF EXISTS idx_clusters_active;
	DROP INDEX IF EXISTS idx_gpio_readings_device_time_desc;
	DROP INDEX IF EXISTS idx_gpio_readings_timestamp_desc;
	DROP INDEX IF EXISTS idx_gpio_devices_node_status;
	DROP INDEX IF EXISTS idx_nodes_cluster_status;
	`

	return db.Exec(sql).Error
}

// createUsersTable creates the users table used for API authentication
func createUsersTable(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT NOT NULL,
		password_hash TEXT NOT NULL,
		role TEXT NOT NULL DEFAULT 'viewer',
		disabled BOOLEAN NOT NULL DEFAULT 0,
		last_login_at DATETIME,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		deleted_at DATETIME
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_users_username ON users(username);
	CREATE INDEX IF NOT EXISTS idx_users_deleted_at ON users(deleted_at);
	`
	return db.Exec(sql).Error
}

// dropUsersTable drops the users table
func dropUsersTable(db *gorm.DB) error {
	return db.Exec("DROP TABLE IF EXISTS users").Error
}

// createJoinTokens creates the join_tokens table and the per-node agent token
func createJoinTokens(db *gorm.DB) error {
	sql := `
	CREATE TABLE IF NOT EXISTS join_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token_hash TEXT NOT NULL,
		description TEXT,
		expires_at DATETIME NOT NULL,
		used_at DATETIME,
		node_id INTEGER,
		created_at DATETIME NOT NULL
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_join_tokens_token_hash ON join_tokens(token_hash);
	ALTER TABLE nodes ADD COLUMN agent_token TEXT;
	`
	return db.Exec(sql).Error
}

// dropJoinTokens drops the join_tokens table and the agent token column
func dropJoinTokens(db *gorm.DB) error {
	return db.Exec("DROP TABLE IF EXISTS join_tokens; ALTER TABLE nodes DROP COLUMN agent_token;").Error
}

// addClusterK3sColumns adds the K3s join token and a status message to clusters
func addClusterK3sColumns(db *gorm.DB) error {
	return db.Exec(`
	ALTER TABLE clusters ADD COLUMN node_token TEXT;
	ALTER TABLE clusters ADD COLUMN status_message TEXT;
	`).Error
}

// dropClusterK3sColumns removes the columns added by addClusterK3sColumns
func dropClusterK3sColumns(db *gorm.DB) error {
	return db.Exec(`
	ALTER TABLE clusters DROP COLUMN status_message;
	ALTER TABLE clusters DROP COLUMN node_token;
	`).Error
}

// canonicalizeNodeMACs rewrites stored MAC addresses to lower case with colons.
// A row whose canonical form is already used by another node is logged and left
// alone rather than failing the migration.
func canonicalizeNodeMACs(db *gorm.DB) error {
	var rows []struct {
		ID         uint
		MACAddress string
	}
	if err := db.Raw("SELECT id, mac_address FROM nodes WHERE mac_address IS NOT NULL AND mac_address <> '' AND deleted_at IS NULL").Scan(&rows).Error; err != nil {
		return err
	}
	taken := make(map[string]uint, len(rows))
	for _, r := range rows {
		if models.CanonicalMAC(r.MACAddress) == r.MACAddress {
			taken[r.MACAddress] = r.ID
		}
	}
	for _, r := range rows {
		want := models.CanonicalMAC(r.MACAddress)
		if want == r.MACAddress {
			continue
		}
		if other, clash := taken[want]; clash {
			log.Printf("migration: node %d keeps MAC %q: its normal form %q is already node %d", r.ID, r.MACAddress, want, other)
			continue
		}
		// A removed node's row still holds its MAC; drop it so the live one can
		// take the normal spelling (the same cleanup a re-join does).
		if err := db.Exec("DELETE FROM nodes WHERE deleted_at IS NOT NULL AND mac_address = ?", want).Error; err != nil {
			return err
		}
		if err := db.Exec("UPDATE nodes SET mac_address = ? WHERE id = ?", want, r.ID).Error; err != nil {
			return err
		}
		taken[want] = r.ID
	}
	return nil
}
