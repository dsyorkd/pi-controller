package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// netFS is where the network collector reads kernel files from. Tests point it
// at a fake tree; in production it is "/".
type netFS struct{ root string }

func (f netFS) path(p string) string { return filepath.Join(f.root, p) }

// GetNetworkInfo reports the node's interfaces, default gateway, DNS servers
// and ARP neighbours so the controller can draw the network map.
func (s *AgentService) GetNetworkInfo(ctx context.Context, _ *pb.GetNetworkInfoRequest) (*pb.GetNetworkInfoResponse, error) {
	return collectNetworkInfo(netFS{root: "/"})
}

func collectNetworkInfo(fs netFS) (*pb.GetNetworkInfoResponse, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	resp := &pb.GetNetworkInfoResponse{Timestamp: timestamppb.Now()}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		info := &pb.NetworkInterfaceInfo{
			Name: ifc.Name,
			Mac:  ifc.HardwareAddr.String(),
			Mtu:  int32(ifc.MTU),
			Up:   ifc.Flags&net.FlagUp != 0,
		}
		if addrs, err := ifc.Addrs(); err == nil {
			for _, a := range addrs {
				info.Addresses = append(info.Addresses, a.String())
			}
		}
		info.Kind, info.VlanId, info.Parent = classifyInterface(fs, ifc.Name)
		info.SpeedMbps = readSpeed(fs, ifc.Name)
		resp.Interfaces = append(resp.Interfaces, info)
	}
	resp.DefaultGateway, resp.DefaultGatewayInterface = parseDefaultRoute(fs)
	resp.DnsServers = parseResolvConf(fs)
	resp.Neighbors = parseARP(fs)
	resp.Routes = networkRoutes(fs)
	return resp, nil
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// classifyInterface works out what kind of interface this is from sysfs and
// /proc/net/vlan, and for a VLAN its id and parent.
func classifyInterface(fs netFS, name string) (kind string, vlanID int32, parent string) {
	if vlanID, parent, ok := parseVLAN(fs, name); ok {
		return "vlan", vlanID, parent
	}
	base := fs.path("/sys/class/net/" + name)
	has := func(rel string) bool { _, err := os.Stat(filepath.Join(base, rel)); return err == nil }
	switch {
	case has("bridge"):
		return "bridge", 0, ""
	case has("bonding"):
		return "bond", 0, ""
	case has("wireless") || has("phy80211"):
		return "wifi", 0, ""
	case has("tun_flags") || strings.HasPrefix(name, "wg") || strings.HasPrefix(name, "tun") || strings.HasPrefix(name, "tailscale"):
		return "tunnel", 0, ""
	case has("device"):
		return "physical", 0, ""
	default:
		// veth pairs, flannel/cni0, docker0 and so on have no backing device.
		return "virtual", 0, ""
	}
}

// parseVLAN reads /proc/net/vlan/<name>, which has lines such as
// "VID: 20 	 REORDER_HDR: 1 ..." and "Device: eth0".
func parseVLAN(fs netFS, name string) (int32, string, bool) {
	f, err := os.Open(fs.path("/proc/net/vlan/" + name))
	if err != nil {
		return 0, "", false
	}
	defer f.Close()
	var id int32
	var parent string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "VID:") {
			fields := strings.Fields(line)
			for i, fld := range fields {
				if fld == "VID:" && i+1 < len(fields) {
					if n, err := strconv.Atoi(fields[i+1]); err == nil {
						id = int32(n)
					}
				}
			}
		}
		if strings.HasPrefix(line, "Device:") {
			parent = strings.TrimSpace(strings.TrimPrefix(line, "Device:"))
		}
	}
	return id, parent, id != 0
}

func readSpeed(fs netFS, name string) int64 {
	n, err := strconv.ParseInt(readTrimmed(fs.path("/sys/class/net/"+name+"/speed")), 10, 64)
	if err != nil || n <= 0 {
		return 0 // virtual and down links report -1 or nothing
	}
	return n
}

// parseDefaultRoute finds the IPv4 default route in /proc/net/route, where
// addresses are little-endian hex.
func parseDefaultRoute(fs netFS) (gateway, iface string) {
	f, err := os.Open(fs.path("/proc/net/route"))
	if err != nil {
		return "", ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || flags&0x2 == 0 { // RTF_GATEWAY
			continue
		}
		gw, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil {
			continue
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(gw))
		return net.IP(b[:]).String(), fields[0]
	}
	return "", ""
}

func parseResolvConf(fs netFS) []string {
	f, err := os.Open(fs.path("/etc/resolv.conf"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}

// parseARP reads the neighbour table. Incomplete entries (flags 0x0) are
// skipped because they have no MAC yet.
func parseARP(fs netFS) []*pb.NetworkNeighbor {
	f, err := os.Open(fs.path("/proc/net/arp"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []*pb.NetworkNeighbor
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || fields[2] == "0x0" || fields[3] == "00:00:00:00:00:00" {
			continue
		}
		out = append(out, &pb.NetworkNeighbor{Ip: fields[0], Mac: fields[3], Interface: fields[5]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ip < out[j].Ip })
	return out
}
