// SPDX-License-Identifier: AGPL-3.0-or-later

package demo

import (
	"errors"
	"io/fs"
	"slices"
	"testing"

	"github.com/crosswax/nasbuster/internal/storage"
)

// Once a pool is unmounted, the kernel shows its mount point empty: what was
// written on the pool goes away with it. The demo kept showing the folders,
// and smb.apply took a share of a pool that is down for a folder created on
// the SD card, and withheld it (R26). A demo kinder than the kernel hides bugs.
func TestPoolFilesHiddenWhileUnmounted(t *testing.T) {
	e := newMDEnv(t)
	mnt := storage.MountPoint("tank")
	share := mnt + "/photos"
	if err := e.s.Files.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	if !e.s.Files.Exists(share) {
		t.Fatal("the share folder is not seen on its mounted pool")
	}

	e.ok(e.s.sim.systemctl, "stop", "srv-cwnsb-tank.mount")
	if e.s.Files.Exists(share) {
		t.Fatal("the share folder is still seen while its pool is not mounted")
	}
	if !e.s.Files.Exists(mnt) {
		t.Fatal("the mount point itself stays, empty")
	}
	if e.s.Files.Exists("/srv/cwnsb/other/photos") {
		t.Fatal("a folder under the mount point of a pool that does not exist")
	}

	e.ok(e.s.sim.systemctl, "start", "srv-cwnsb-tank.mount")
	if !e.s.Files.Exists(share) {
		t.Fatal("the share folder did not come back with its pool")
	}
}

// Every read hides an unmounted pool, not only Exists: a code that read
// .cwnsb/ids.json on a pool that is down worked in the demo and failed on a
// Pi (R28). What is written under the empty mount point lands on the SD card,
// and goes out of sight, without mixing, once the pool is mounted again.
func TestUnmountedPoolReadsAsTheKernelShowsIt(t *testing.T) {
	e := newMDEnv(t)
	mnt := storage.MountPoint("tank")
	ids := mnt + "/.cwnsb/ids.json"
	if err := e.s.Files.WriteFile(ids, []byte(`{"next":1003}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.ok(e.s.sim.systemctl, "stop", "srv-cwnsb-tank.mount")
	if _, err := e.s.Files.ReadFile(ids); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ids.json read on a pool that is not mounted: %v", err)
	}
	if _, err := e.s.Files.ReadFileIn(mnt, ".cwnsb/ids.json", 1<<20); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadFileIn: %v", err)
	}
	if names, err := e.s.Files.ReadDir(mnt); err != nil || len(names) != 0 {
		t.Fatalf("the mount point lists %v, %v: the kernel shows it empty", names, err)
	}
	if _, err := e.s.Files.ReadDir(mnt + "/.cwnsb"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir under the mount point: %v", err)
	}
	if err := e.s.Files.Remove(ids); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Remove reached the pool: %v", err)
	}
	e.s.Files.RemoveAll(mnt + "/.cwnsb")

	// Written now, it goes on the SD card.
	if err := e.s.Files.WriteFile(mnt+"/photos/on-sd.txt", []byte("sd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if names, _ := e.s.Files.ReadDir(mnt); !slices.Equal(names, []string{"photos"}) {
		t.Fatalf("on the SD card: %v", names)
	}

	e.ok(e.s.sim.systemctl, "start", "srv-cwnsb-tank.mount")
	if b, err := e.s.Files.ReadFile(ids); err != nil || string(b) != `{"next":1003}` {
		t.Fatalf("the pool's file after the mount: %q, %v", b, err)
	}
	if e.s.Files.Exists(mnt + "/photos/on-sd.txt") {
		t.Fatal("a file written on the SD card shows through the mounted pool")
	}
	if names, _ := e.s.Files.ReadDir(mnt); !slices.Equal(names, []string{".cwnsb"}) {
		t.Fatalf("the mounted pool lists %v", names)
	}
	// And it is still there, under the pool, once it is unmounted again.
	e.ok(e.s.sim.systemctl, "stop", "srv-cwnsb-tank.mount")
	if b, err := e.s.Files.ReadFile(mnt + "/photos/on-sd.txt"); err != nil || string(b) != "sd" {
		t.Fatalf("the SD card's file: %q, %v", b, err)
	}
}
