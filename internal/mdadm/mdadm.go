// Package mdadm reads mdadm's output: --export and plain --detail/--examine.
package mdadm

import (
	"sort"
	"strconv"
	"strings"
)

// ParseExport reads KEY=value lines (mdadm --export, blkid -o export).
func ParseExport(s string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = strings.Trim(value, `'"`)
		}
	}
	return values
}

// plainDetailKeys maps the labels of plain mdadm --detail/--examine output
// to the --export key names.
var plainDetailKeys = map[string]string{
	"Raid Level":   "MD_LEVEL",
	"Raid Devices": "MD_DEVICES",
	"Version":      "MD_METADATA",
	"UUID":         "MD_UUID",
	"Array UUID":   "MD_UUID",
	"Name":         "MD_NAME",
	"Events":       "MD_EVENTS",
}

// ParsePlainDetail reads plain `mdadm --detail` or `--examine` output into the
// same keys --export uses.
func ParsePlainDetail(s string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		// "   Raid Level : raid10"
		if label, value, ok := strings.Cut(line, " : "); ok {
			key, known := plainDetailKeys[strings.TrimSpace(label)]
			if !known || values[key] != "" {
				continue
			}
			value = strings.TrimSpace(value)
			if key == "MD_NAME" {
				// "UGREEN-DATA-x86_64-106361  (local to host X)" -> the first word
				value = strings.Fields(value + " ")[0]
			}
			values[key] = value
			continue
		}

		// Member table: "  0   8   51   0   active sync set-A   /dev/sdd3"
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		dev := fields[len(fields)-1]
		if !strings.HasPrefix(dev, "/dev/") {
			continue
		}
		if _, err := strconv.Atoi(fields[0]); err != nil {
			continue
		}
		role := fields[3]
		if _, err := strconv.Atoi(role); err != nil {
			role = "spare"
		}
		prefix := "MD_DEVICE_" + strings.ReplaceAll(strings.TrimPrefix(dev, "/"), "/", "_")
		values[prefix+"_ROLE"] = role
		values[prefix+"_DEV"] = dev
	}
	return values
}

// Members returns the member devices (/dev/sda5...) listed in parsed
// --detail or --examine output, sorted.
func Members(values map[string]string) []string {
	var out []string
	for key, value := range values {
		if strings.HasPrefix(key, "MD_DEVICE_") && strings.HasSuffix(key, "_DEV") {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}
