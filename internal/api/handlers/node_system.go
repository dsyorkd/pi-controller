package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	notImplemented   = "Not Implemented"
	validationFailed = "Validation Failed"
	needsAgents      = "Node system view needs node agents"
)

// unavailable answers 501 and reports true when the controller has no agent
// client, which the system routes need.
func (h *NodeSystemHandler) unavailable(c *gin.Context) bool {
	if h.service != nil {
		return false
	}
	c.JSON(http.StatusNotImplemented, gin.H{"error": notImplemented, "message": needsAgents})
	return true
}

// NodeSystemHandler serves a node's operating system inventory.
type NodeSystemHandler struct {
	service *services.NodeSystemService
	logger  logger.Interface
}

// NewNodeSystemHandler creates the handler. A nil service answers 501.
func NewNodeSystemHandler(service *services.NodeSystemService, log logger.Interface) *NodeSystemHandler {
	return &NodeSystemHandler{service: service, logger: log.WithField("handler", "node_system")}
}

// Get returns the node's disks, mounts, services, pending updates, time sync
// and DNS, read live from its agent.
func (h *NodeSystemHandler) Get(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	inv, err := h.service.Inventory(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's system inventory") {
		return
	}
	c.JSON(http.StatusOK, inv)
}

// fail answers an error and reports whether there was one.
func (h *NodeSystemHandler) fail(c *gin.Context, err error, message string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, services.ErrAgentTooOld) {
		c.JSON(http.StatusNotImplemented, gin.H{"error": notImplemented, "message": "This node's agent is too old for this view. Update the agent on the node."})
		return true
	}
	respondServiceError(c, h.logger, err, "Node or service", message)
	return true
}

// ServiceAction starts, stops, restarts, enables or disables a service. Admin
// only; every attempt is audited.
func (h *NodeSystemHandler) ServiceAction(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	svc, err := h.service.ServiceAction(c.Request.Context(), id, c.Param("unit"), c.Param("action"), middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change the service") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"service": svc})
}

// PlanPower says what a reboot or shutdown would interrupt.
func (h *NodeSystemHandler) PlanPower(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.PowerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action (reboot or shutdown)"})
		return
	}
	out, err := h.service.PlanPowerFor(c.Request.Context(), id, req.Action, req.Trial)
	if h.fail(c, err, "Failed to plan the restart") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplyPower reboots or shuts a node down. Admin only; audited.
func (h *NodeSystemHandler) ApplyPower(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.PowerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action (reboot or shutdown)"})
		return
	}
	out, err := h.service.ApplyPower(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to restart the node") {
		return
	}
	c.JSON(http.StatusAccepted, out)
}

// PowerState is where the latest reboot or shutdown stands.
func (h *NodeSystemHandler) PowerState(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"power": h.service.PowerState(id)})
}

// PlanFormat says what is on a disk and whether it may be formatted. Nothing is written.
func (h *NodeSystemHandler) PlanFormat(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.FormatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a disk (such as /dev/sdb) and a filesystem"})
		return
	}
	out, err := h.service.PlanFormat(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to plan the format") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplyFormat erases a disk. Admin only; audited, with what the disk held.
func (h *NodeSystemHandler) ApplyFormat(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.FormatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a disk, a filesystem, the disk's name and serial number and the plan's digest"})
		return
	}
	out, err := h.service.ApplyFormat(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to format the disk") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PlanPartition says what a partition change would do and whether it is allowed. Nothing is written.
func (h *NodeSystemHandler) PlanPartition(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.PartitionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action (add, label or type) and a disk such as /dev/sdb"})
		return
	}
	out, err := h.service.PlanPartition(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to plan the partition change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplyPartition makes one partition change. Admin only; audited, with the table saved first.
func (h *NodeSystemHandler) ApplyPartition(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.PartitionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send the plan's request with the disk's serial number, the plan's digest and the confirmation"})
		return
	}
	out, err := h.service.ApplyPartition(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change the partition table") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PlanLvm says what an LVM change would do and whether it is allowed. Nothing is written.
func (h *NodeSystemHandler) PlanLvm(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.LvmRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action (createvg, createlv or extendlv) and the names it needs"})
		return
	}
	out, err := h.service.PlanLvm(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to plan the LVM change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplyLvm makes one LVM change. Admin only; audited.
func (h *NodeSystemHandler) ApplyLvm(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.LvmRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send the plan's request with the plan's digest and the confirmation"})
		return
	}
	out, err := h.service.ApplyLvm(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change LVM") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PlanRaid says what a RAID change would do and whether it is allowed. Nothing is written.
func (h *NodeSystemHandler) PlanRaid(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.RaidRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action (create, addspare, remove, replace, saveconf or stop) and the names it needs"})
		return
	}
	out, err := h.service.PlanRaid(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to plan the RAID change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplyRaid makes one RAID change. Admin only; audited.
func (h *NodeSystemHandler) ApplyRaid(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.RaidRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send the plan's request with the plan's digest and the confirmation"})
		return
	}
	out, err := h.service.ApplyRaid(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change RAID") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ServiceLogs returns the newest journal lines of a service.
func (h *NodeSystemHandler) ServiceLogs(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	lines, err := strconv.Atoi(c.DefaultQuery("lines", "200"))
	if err != nil || lines < 1 || lines > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "lines must be a number from 1 to 1000"})
		return
	}
	out, err := h.service.ServiceLogs(c.Request.Context(), id, c.Param("unit"), lines)
	if h.fail(c, err, "Failed to read the service's log") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"lines": out})
}

// DiskHealth returns the SMART health of the node's disks.
func (h *NodeSystemHandler) DiskHealth(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.DiskHealth(c.Request.Context(), id, c.Query("refresh") == "1")
	if h.fail(c, err, "Failed to read the node's disk health") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"disks": out.GetDisks(), "smartctl_installed": out.GetSmartctlInstalled(), "message": out.GetMessage(), "age_seconds": out.GetAgeSeconds()})
}

// SSH returns how the node's sshd is set up and who can log in. Admin only: it lists accounts and key fingerprints. Read only.
func (h *NodeSystemHandler) SSH(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.SSH(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's SSH setup") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Security returns the node's security posture: automatic updates, failed logins, fail2ban, AppArmor or SELinux,
// sudo rules and accounts. Admin only (it names accounts and weak spots). Read only; no password or hash is ever sent.
func (h *NodeSystemHandler) Security(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Security(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's security settings") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Sensors returns a node's temperatures, fans, voltages, power and throttling. Read only.
func (h *NodeSystemHandler) Sensors(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Sensors(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's sensors") {
		return
	}
	c.JSON(http.StatusOK, sensorsBody(out))
}

// The generated message types leave a zero out of the JSON, which would turn a stopped fan, a 0 V rail or a
// battery at 0% into "unknown". These copies always send the numbers; a reading the node could not take is not
// in the list at all, and an unknown charge is -1.
type sensorReadingJSON struct {
	Source   string  `json:"source,omitempty"`
	Name     string  `json:"name,omitempty"`
	Kind     string  `json:"kind,omitempty"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	High     float64 `json:"high"`
	Critical float64 `json:"critical"`
}

type sensorCPUJSON struct {
	Known      bool   `json:"known"`
	CurrentKHz int64  `json:"current_khz"`
	MinKHz     int64  `json:"min_khz"`
	MaxKHz     int64  `json:"max_khz"`
	Governor   string `json:"governor,omitempty"`
}

type sensorSupplyJSON struct {
	Name            string `json:"name,omitempty"`
	Type            string `json:"type,omitempty"`
	Status          string `json:"status,omitempty"`
	CapacityPercent int32  `json:"capacity_percent"`
	Online          bool   `json:"online"`
	OnlineKnown     bool   `json:"online_known"`
}

type sensorsJSON struct {
	Readings  []sensorReadingJSON `json:"readings"`
	Throttle  *pb.ThrottleState   `json:"throttle,omitempty"`
	CPU       *sensorCPUJSON      `json:"cpu,omitempty"`
	Supplies  []sensorSupplyJSON  `json:"supplies"`
	Warnings  []string            `json:"warnings,omitempty"`
	Pi        bool                `json:"pi"`
	Truncated bool                `json:"truncated,omitempty"`
}

func sensorsBody(in *pb.GetSensorsResponse) sensorsJSON {
	out := sensorsJSON{Readings: []sensorReadingJSON{}, Supplies: []sensorSupplyJSON{}, Throttle: in.GetThrottle(), Warnings: in.GetWarnings(), Pi: in.GetPi(), Truncated: in.GetTruncated()}
	for _, r := range in.GetReadings() {
		out.Readings = append(out.Readings, sensorReadingJSON{Source: r.GetSource(), Name: r.GetName(), Kind: r.GetKind(), Value: r.GetValue(), Unit: r.GetUnit(), High: r.GetHigh(), Critical: r.GetCritical()})
	}
	if c := in.GetCpu(); c != nil {
		out.CPU = &sensorCPUJSON{Known: c.GetKnown(), CurrentKHz: c.GetCurrentKhz(), MinKHz: c.GetMinKhz(), MaxKHz: c.GetMaxKhz(), Governor: c.GetGovernor()}
	}
	for _, p := range in.GetSupplies() {
		out.Supplies = append(out.Supplies, sensorSupplyJSON{Name: p.GetName(), Type: p.GetType(), Status: p.GetStatus(), CapacityPercent: p.GetCapacityPercent(), Online: p.GetOnline(), OnlineKnown: p.GetOnlineKnown()})
	}
	return out
}

// Sysctl returns the kernel settings the page offers, with their running and saved values. Admin only; read only.
func (h *NodeSystemHandler) Sysctl(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Sysctl(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's kernel settings") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Hosts returns the node's hosts file. Admin only; read only.
func (h *NodeSystemHandler) Hosts(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Hosts(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's hosts file") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Swap returns the node's swap areas. Admin only; read only.
func (h *NodeSystemHandler) Swap(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Swap(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's swap") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Network returns the node's interfaces (with their MTU) and IPv4 routes. Admin only; read only.
func (h *NodeSystemHandler) Network(c *gin.Context) {
	if id, ok := h.readyFor(c); ok {
		out, err := h.service.Network(c.Request.Context(), id)
		if !h.fail(c, err, "Failed to read the node's network") {
			c.JSON(http.StatusOK, out)
		}
	}
}

// Files lists one folder on the node (?path=/etc). Admin only; read only.
func (h *NodeSystemHandler) Files(c *gin.Context) {
	if id, ok := h.readyFor(c); ok {
		out, err := h.service.Files(c.Request.Context(), id, c.DefaultQuery("path", "/"), middleware.GetUsername(c))
		if !h.fail(c, err, "Failed to list the folder") {
			c.JSON(http.StatusOK, out)
		}
	}
}

// FileContent returns one text file on the node (?path=/etc/hostname). Admin only; read only.
func (h *NodeSystemHandler) FileContent(c *gin.Context) {
	if id, ok := h.readyFor(c); ok {
		out, err := h.service.FileContent(c.Request.Context(), id, c.Query("path"), middleware.GetUsername(c))
		if !h.fail(c, err, "Failed to read the file") {
			c.JSON(http.StatusOK, out)
		}
	}
}

// readyFor answers false (after replying) when system access is off or the node id is bad.
func (h *NodeSystemHandler) readyFor(c *gin.Context) (uint, bool) {
	if h.unavailable(c) {
		return 0, false
	}
	return parseID(c, "node")
}

// Locale returns the node's language and console keyboard layout. Admin only; read only.
func (h *NodeSystemHandler) Locale(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Locale(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's language and keyboard") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Modules returns the node's kernel modules. Admin only; read only.
func (h *NodeSystemHandler) Modules(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Modules(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's kernel modules") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Devices returns the node's USB and PCI devices. Admin only; read only.
func (h *NodeSystemHandler) Devices(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Devices(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's devices") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// StorageLayout returns the node's partition tables, LVM volumes and RAID arrays. Admin only; read only.
func (h *NodeSystemHandler) StorageLayout(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.StorageLayout(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's storage layout") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Firmware returns the node's firmware versions and updates on offer. Admin only; read only.
func (h *NodeSystemHandler) Firmware(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Firmware(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's firmware") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// AccessControl returns the node's SELinux and AppArmor state. Admin only; read only.
func (h *NodeSystemHandler) AccessControl(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.AccessControl(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's access control state") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Certificates returns the node's trusted certificate authorities. Admin only; read only.
func (h *NodeSystemHandler) Certificates(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Certificates(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's trusted certificates") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Processes returns the node's running processes. Admin only (command lines can hold secrets); read only.
func (h *NodeSystemHandler) Processes(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Processes(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's processes") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Accounts returns the node's users and groups, with no password hash. Admin only; read only.
func (h *NodeSystemHandler) Accounts(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Accounts(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's users and groups") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Jobs returns the node's scheduled jobs. Admin only (a command line can hold a secret); read only.
func (h *NodeSystemHandler) Jobs(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Jobs(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's scheduled jobs") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Logs returns journal entries through the filters in the query: unit, priority, since, boot, kernel, text, lines.
// Admin only (a log can hold anything a program printed); read only.
func (h *NodeSystemHandler) Logs(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	prio, err := strconv.Atoi(c.DefaultQuery("priority", "-1"))
	if err != nil || prio < -1 || prio > 7 {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "priority is a number from 0 to 7"})
		return
	}
	lines, err := strconv.Atoi(c.DefaultQuery("lines", "200"))
	if err != nil || lines < 1 || lines > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "lines must be a number from 1 to 1000"})
		return
	}
	req := &pb.GetLogsRequest{Unit: c.Query("unit"), Priority: int32(prio), Since: c.Query("since"), Boot: c.Query("boot"),
		Kernel: c.Query("kernel") == "true", Text: c.Query("text"), Lines: int32(lines)}
	if len(req.Unit) > 120 || len(req.Text) > 100 || strings.ContainsAny(req.Text+req.Unit, "\r\n\x00") {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "the unit or the text is too long or has a line break"})
		return
	}
	out, err := h.service.Logs(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to read the node's log") {
		return
	}
	c.JSON(http.StatusOK, logsBody(out))
}

// Firewall returns the node's firewall and what is listening on it. Admin only (it shows what the node exposes); read only.
func (h *NodeSystemHandler) Firewall(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Firewall(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's firewall") {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"backend": out.GetBackend(), "active": out.GetActive(), "installed": out.GetInstalled(),
		"default_incoming": out.GetDefaultIncoming(), "default_outgoing": out.GetDefaultOutgoing(),
		"rules": out.GetRules(), "raw": out.GetRaw(), "listening": out.GetListening(),
		"warnings": out.GetWarnings(), "truncated": out.GetTruncated(),
		"families": out.GetFamilies(), "verdict": out.GetVerdict(), "exposed": out.GetExposed(), "hidden_rules": out.GetHiddenRules(),
	})
}

// Actions lists what has been changed on the node, newest first.
func (h *NodeSystemHandler) Actions(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Actions(id, 100)
	if h.fail(c, err, "Failed to list the node's actions") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"actions": out})
}

// packageJobRequest is the body of a package action.
type packageJobRequest struct {
	Action       string   `json:"action"`
	Packages     []string `json:"packages"`
	AllowNetboot bool     `json:"allow_netboot"`
}

// StartPackageJob starts install, remove, refresh or upgrade_all. Admin only.
func (h *NodeSystemHandler) StartPackageJob(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req packageJobRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action and, for install and remove, a list of packages"})
		return
	}
	job, err := h.service.StartPackageJob(c.Request.Context(), id, req.Action, req.Packages, req.AllowNetboot, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to start the package job") {
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"job_id": job})
}

// PreviewPackageJob shows what a package request would remove, without running
// it. Admin only, like the request itself.
func (h *NodeSystemHandler) PreviewPackageJob(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req packageJobRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action and, for install and remove, a list of packages"})
		return
	}
	out, err := h.service.PreviewPackageJob(c.Request.Context(), id, req.Action, req.Packages)
	if h.fail(c, err, "Failed to preview the package change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PlanSystemChange shows what a change to the node's name, time or DNS would do. Admin only.
func (h *NodeSystemHandler) PlanSystemChange(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.SystemChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a kind (hostname, timezone, ntp or dns) and its values"})
		return
	}
	out, err := h.service.PlanSystemChange(c.Request.Context(), id, req)
	if h.fail(c, err, "Failed to plan the change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// ApplySystemChange applies a change. The node rolls it back by itself unless
// it is checked and confirmed. Admin only; every attempt is audited.
func (h *NodeSystemHandler) ApplySystemChange(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.SystemChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a kind (hostname, timezone, ntp or dns) and its values"})
		return
	}
	out, err := h.service.ApplySystemChange(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to apply the change") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// LatestSystemChange reports the newest change on the node, or 204 when nothing has been changed on it yet. Admin only.
func (h *NodeSystemHandler) LatestSystemChange(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.LatestSystemChange(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the change") {
		return
	}
	if out == nil {
		c.Status(http.StatusNoContent) // nothing has been changed on this node yet
		return
	}
	c.JSON(http.StatusOK, out)
}

// PackageJob returns a package job's state and its output from ?from=N.
func (h *NodeSystemHandler) PackageJob(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	from, err := strconv.Atoi(c.DefaultQuery("from", "0"))
	if err != nil || from < 0 || from > 100_000_000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "from must be a line number"})
		return
	}
	job := c.Param("job")
	if job == "latest" {
		job = ""
	}
	out, err := h.service.PackageJob(c.Request.Context(), id, job, from)
	if h.fail(c, err, "Failed to read the package job") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// RetryRollback runs the roll back of a stuck change again. Admin only; audited.
func (h *NodeSystemHandler) RetryRollback(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.RetryRollback(c.Request.Context(), id, c.Param("change_id"), middleware.GetUsername(c))
	if h.fail(c, err, "Failed to try the roll back again") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// BootLine shows the kernel command line and what can be changed. Admin only.
func (h *NodeSystemHandler) BootLine(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.BootLine(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the kernel command line") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// BootLineAction stages, keeps, discards or restores a change of the kernel command line. Admin only; audited.
func (h *NodeSystemHandler) BootLineAction(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.BootLineRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action"})
		return
	}
	out, err := h.service.BootLineAction(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change the kernel command line") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PiConfig shows the hardware settings in a Raspberry Pi's config.txt. Admin only.
func (h *NodeSystemHandler) PiConfig(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.PiConfig(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read config.txt") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// PiConfigAction stages, keeps or discards a change of config.txt. Admin only; audited.
func (h *NodeSystemHandler) PiConfigAction(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.PiConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send an action"})
		return
	}
	out, err := h.service.PiConfigAction(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change config.txt") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// Wifi shows a node's Wi-Fi devices, saved networks and the networks in range. Admin only. It carries no secret.
func (h *NodeSystemHandler) Wifi(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Wifi(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the Wi-Fi settings") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// logEntryJSON is a journal entry with every field always present: priority 0 (emergency) and an unknown time
// are real values, and the generated type leaves zeros out.
type logEntryJSON struct {
	TimeMs   int64  `json:"time_ms"`
	Priority int32  `json:"priority"`
	Source   string `json:"source"`
	Message  string `json:"message"`
}

type logsJSON struct {
	Entries   []logEntryJSON `json:"entries"`
	Truncated bool           `json:"truncated"`
	Scanned   int32          `json:"scanned"`
}

func logsBody(in *pb.GetLogsResponse) logsJSON {
	out := logsJSON{Entries: []logEntryJSON{}, Truncated: in.GetTruncated(), Scanned: in.GetScanned()}
	for _, e := range in.GetEntries() {
		out.Entries = append(out.Entries, logEntryJSON{TimeMs: e.GetTimeMs(), Priority: e.GetPriority(), Source: e.GetSource(), Message: e.GetMessage()})
	}
	return out
}
