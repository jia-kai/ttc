package rail

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGPURequiresMatchingInstance(t *testing.T) {
	dir := t.TempDir()
	for _, gpu := range []bool{false, true} {
		data := `{"version":1,"workdir":"/project"}` // No gpu field on older instances.
		if gpu {
			data = `{"version":2,"workdir":"/project","gpu":true}`
		}
		if err := os.WriteFile(filepath.Join(dir, "instance.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := readInstance(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := info.checkAttach("/project", gpu); err != nil {
			t.Fatal(err)
		}
		if err := info.checkAttach("/project", !gpu); err == nil || !strings.Contains(err.Error(), "--gpu") {
			t.Fatalf("mismatched instance mode: %v", err)
		}
	}
}

func TestGPUOptInAndDeviceValidation(t *testing.T) {
	f := newMountFixture(t)
	for _, name := range []string{"card0", "controlD64", "renderD1", "renderD128.bak"} {
		f.file(t, "/dev/dri/"+name)
	}
	f.opts.GPU = true
	if _, err := f.plan(t.Context()); err == nil || !strings.Contains(err.Error(), "--gpu: no DRM render device") {
		t.Fatalf("missing render device: %v", err)
	}
	f.link(t, "/dev/dri/renderD128", "card0")
	if _, err := f.plan(t.Context()); err == nil || !strings.Contains(err.Error(), "not the expected DRM") {
		t.Fatalf("accepted render node symlink: %v", err)
	}
	f.opts.GPU = false
	plan := f.mustPlan(t)
	for _, op := range plan.filesystem {
		if op.kind == filesystemRenderNode || mountContains("/sys", op.dest) || mountContains("/dev/dri", op.dest) {
			t.Fatalf("default exposes GPU: %+v", op)
		}
	}
	for _, obs := range plan.hostObservations {
		if mountContains(f.host("/dev/dri"), obs.key.path) || mountContains(f.host("/sys"), obs.key.path) {
			t.Fatalf("default inspected GPU: %v", obs.key)
		}
	}
}

func TestGPUMetadataConflicts(t *testing.T) {
	f := newMountFixture(t)
	f.opts.GPU = true
	f.link(t, f.opts.Workdir+"/alias", "/sys")
	for _, policy := range []Policy{
		{Mounts: []Mount{{Source: "/usr", Dest: f.opts.Workdir + "/alias/dev"}}},
		{Denies: []string{"/sys/dev/char/226:128/device"}},
	} {
		f.opts.Policy = policy
		if _, err := f.plan(t.Context()); err == nil || !strings.Contains(err.Error(), "conflicts with DRM metadata") {
			t.Fatalf("metadata conflict: %v", err)
		}
	}
}

func TestGPUSkipsNonPCIWithoutMounts(t *testing.T) {
	f := newMountFixture(t)
	f.link(t, "/sys/dev/char/226:129", "/sys/devices/platform/gpu/drm/renderD129")
	f.link(t, "/sys/devices/platform/gpu/subsystem", "/sys/bus/platform")
	p := mountPlanner{root: f.root}
	if err := p.addRenderNode(t.Context(), 129); !errors.Is(err, errNonPCI) || len(p.plan.filesystem) != 0 {
		t.Fatalf("non-PCI node: %+v, %v", p.plan.filesystem, err)
	}
}

func TestGPUConstrainedSysfsAndBubblewrap(t *testing.T) {
	f := newMountFixture(t)
	const pci = "/sys/devices/pci0000:00/0000:00:02.0"
	const char = "/sys/dev/char/226:128"
	const node = "/dev/dri/renderD128"
	f.link(t, char, "../../devices/pci0000:00/0000:00:02.0/drm/renderD128")
	f.link(t, pci+"/subsystem", "../../../bus/pci")
	f.file(t, pci+"/drm/renderD128/uevent")
	attrs := []string{"uevent", "vendor", "device", "revision", "subsystem_vendor", "subsystem_device"}
	for _, attr := range attrs {
		f.file(t, pci+"/"+attr)
	}
	// Exercise the namespace after device validation without mknod privileges.
	p := mountPlanner{root: f.root, plan: *f.mustPlan(t)}
	before := len(p.plan.filesystem)
	if err := p.addRenderNode(t.Context(), 128); err != nil {
		t.Fatal(err)
	}
	if added := len(p.plan.filesystem) - before; added != len(attrs)+4 {
		t.Fatalf("unexpected GPU operations: %+v", p.plan.filesystem[before:])
	}
	requireFilesystemOperation(t, &p.plan, filesystemOperation{kind: filesystemBind, source: f.host("/usr"), dest: "/usr"})
	requireFilesystemOperation(t, &p.plan, filesystemOperation{kind: filesystemSymlink, source: "/sys/bus/pci", dest: char + "/device/subsystem"})
	requireFilesystemOperation(t, &p.plan, filesystemOperation{kind: filesystemSymlink, source: "../..", dest: char + "/device/drm/renderD128"})
	requireFilesystemOperation(t, &p.plan, filesystemOperation{kind: filesystemBind, source: f.host(pci + "/drm/renderD128/uevent"), dest: char + "/uevent"})
	for _, attr := range attrs {
		requireFilesystemOperation(t, &p.plan, filesystemOperation{kind: filesystemBind, source: f.host(pci + "/" + attr), dest: char + "/device/" + attr})
	}
	cmd, err := bubblewrapInvocation(p.plan, sandboxProcess{command: []string{"probe"}})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(cmd.args, "--dev-bind")
	if i < 0 || i <= slices.Index(cmd.args, "--dev") || cmd.args[i+1] != f.host(node) || cmd.args[i+2] != node || slices.Contains(cmd.args[i+1:], "--dev-bind") {
		t.Fatalf("unexpected device binds: %q", cmd.args)
	}
	p.plan.hostObservations = p.inspection.freeze()
	if err := os.Remove(f.host(pci + "/vendor")); err != nil {
		t.Fatal(err)
	}
	if err := p.plan.validateHost(t.Context()); err == nil {
		t.Fatal("missed GPU metadata replacement")
	}
}

func TestBubblewrapRejectsNonRenderDeviceBinds(t *testing.T) {
	for _, path := range []string{"/dev/dri", "/dev/dri/card0", "/dev/dri/renderD128/subdir", "/dev/mem"} {
		op := filesystemOperation{kind: filesystemRenderNode, source: path, dest: path}
		if err := op.validateBubblewrap(); err == nil {
			t.Fatalf("accepted device bind of %s", path)
		}
	}
}
