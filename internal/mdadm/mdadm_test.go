package mdadm

import (
	"reflect"
	"testing"
)

func TestMembers(t *testing.T) {
	out := `/dev/md3:
           Version : 1.2
        Raid Level : raid5
              UUID : 6636f82d:770b89ee:4ac18204:5eef4707

    Number   Major   Minor   RaidDevice State
       0       8        5        0      active sync   /dev/sda5
       -       0        0        1      removed
       3       8       53        2      active sync   /dev/sdd5
`
	m := ParsePlainDetail(out)
	if m["MD_LEVEL"] != "raid5" || m["MD_UUID"] != "6636f82d:770b89ee:4ac18204:5eef4707" {
		t.Fatalf("%v", m)
	}
	if got := Members(m); !reflect.DeepEqual(got, []string{"/dev/sda5", "/dev/sdd5"}) {
		t.Fatalf("%v", got)
	}
}
