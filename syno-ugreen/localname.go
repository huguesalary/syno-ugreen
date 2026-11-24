package main

// Working out this NAS's md name from its hardware, the way storage_serv does.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
)

// Where the NAS serial number can be read, in order. storage_serv reads the
// factory files; DMI holds the same serial.
var serialFiles = []string{"/tmp/factory/sn.txt", "/sys/class/dmi/id/product_serial"}

// mdNameFor builds UGREEN-DATA-<platform>-<last 6 characters of the serial>.
func mdNameFor(platform, serial string) (string, error) {
	platform, serial = strings.TrimSpace(platform), strings.TrimSpace(serial)
	if platform == "" {
		return "", errors.New("empty platform")
	}
	if strings.ContainsAny(serial, " \t") {
		// Placeholders such as "Default string" or "To be filled by O.E.M."
		return "", fmt.Errorf("%q is not a serial number", serial)
	}
	if len(serial) < 6 {
		return "", fmt.Errorf("serial %q is shorter than 6 characters", serial)
	}
	name := fmt.Sprintf("UGREEN-DATA-%s-%s", platform, serial[len(serial)-6:])
	if !localNameRe.MatchString(name) {
		return "", fmt.Errorf("%q does not look like UGREEN-DATA-<platform>-<6 chars>", name)
	}
	return name, nil
}

// hardwareMDName returns the md name built from `uname -m` and the NAS serial,
// and the file the serial came from.
func hardwareMDName(r *Runner) (name, source string, err error) {
	platform, err := r.Query("uname", "-m")
	if err != nil {
		return "", "", err
	}
	var problems []string
	for _, path := range serialFiles {
		b, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(b)) == "" {
			continue
		}
		name, err := mdNameFor(platform, string(b))
		if err != nil {
			problems = append(problems, path+": "+err.Error())
			continue
		}
		return name, path, nil
	}
	if len(problems) > 0 {
		return "", "", errors.New(strings.Join(problems, "; "))
	}
	return "", "", fmt.Errorf("no serial number found in %s", strings.Join(serialFiles, " or "))
}

// localMDName returns this NAS's md name, built from its hardware alone, and
// the file the serial came from.
func localMDName(r *Runner) (name, source string, err error) {
	name, serialFile, err := hardwareMDName(r)
	if err != nil {
		return "", "", fmt.Errorf("cannot work out the local md name: %w - pass --md-name "+
			"UGREEN-DATA-<platform>-<last 6 chars of NAS serial>", err)
	}
	return name, "NAS serial in " + serialFile, nil
}

// skippedInterfacePrefixes are the interface names UGOS's nets.GetInterfaces
// leaves out, besides loopback.
var skippedInterfacePrefixes = []string{"docker", "veth", "virbr", "vnet", "br-"}

// netInterface is the part of a network interface localVGID needs.
type netInterface struct {
	Name     string
	MAC      string // e.g. 6c:1f:f7:ad:83:ed; empty when it has none
	Loopback bool
}

// netInterfaces lists the network interfaces in kernel index order, the order
// UGOS sees them in (it uses the same net.Interfaces call).
func netInterfaces() ([]netInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]netInterface, 0, len(ifaces))
	for _, i := range ifaces {
		out = append(out, netInterface{Name: i.Name, MAC: i.HardwareAddr.String(), Loopback: i.Flags&net.FlagLoopback != 0})
	}
	return out, nil
}

// vgIDFrom returns the <id> of ug_<id>_<time>_poolN the way UGOS's CreatePool
// builds it (device.LastNCharsWithMac(6)): the first interface, in kernel index
// order, that is not loopback, not a Docker/VM/bridge interface and has a MAC
// address; its MAC without colons, in capitals, last 6 characters.
func vgIDFrom(ifaces []netInterface) (id, name string, err error) {
	for _, i := range ifaces {
		if i.Loopback || i.MAC == "" || slices.ContainsFunc(skippedInterfacePrefixes, func(p string) bool {
			return strings.HasPrefix(i.Name, p)
		}) {
			continue
		}
		hex := strings.ToUpper(strings.ReplaceAll(i.MAC, ":", ""))
		if len(hex) < 6 {
			continue
		}
		return hex[len(hex)-6:], i.Name, nil
	}
	return "", "", errors.New("no network interface with a MAC address found to take the VG id from - pass --vg-id")
}

// localVGID returns this NAS's VG id and the interface it came from.
func localVGID() (id, source string, err error) {
	ifaces, err := netInterfaces()
	if err != nil {
		return "", "", err
	}
	id, name, err := vgIDFrom(ifaces)
	if err != nil {
		return "", "", err
	}
	return id, "MAC address of " + name + ", the first network interface", nil
}

// poolMismatches lists existing pools whose md name or VG id differ from the
// ones worked out from the hardware. They are only reported: the names never
// come from other pools.
func poolMismatches(pools []PoolRow, mdName, vgID string) []string {
	var out []string
	for _, p := range pools {
		if mdName != "" && localNameRe.MatchString(p.MDName) && p.MDName != mdName {
			out = append(out, fmt.Sprintf("existing %s uses md name %s, not %s", p.Name, p.MDName, mdName))
		}
		if m := vgNameRe.FindStringSubmatch(p.VGName); vgID != "" && m != nil && m[1] != vgID {
			out = append(out, fmt.Sprintf("existing %s uses VG id %s, not %s", p.Name, m[1], vgID))
		}
	}
	return out
}
