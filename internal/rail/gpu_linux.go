package rail

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

var renderPath = regexp.MustCompile(`^/dev/dri/renderD[0-9]+$`)
var errNonPCI = errors.New("not a PCI render device")

// planGPU uses the traditional DRM render minor range. Do not trust a filename
// alone: --dev-bind, unlike ordinary rail binds, enables device operations.
func (p *mountPlanner) planGPU(ctx context.Context, denies []string) error {
	// Synthetic metadata must never follow links into a user-provided mount,
	// create files on the host or override a deny.
	conflicts := func(path string) bool {
		return mountContains(path, "/sys/dev/char") || mountContains("/sys/dev/char", path)
	}
	for _, op := range p.plan.filesystem {
		if conflicts(op.dest) {
			return fmt.Errorf("mount %q conflicts with DRM metadata", op.dest)
		}
	}
	for _, path := range denies {
		if conflicts(path) {
			return fmt.Errorf("deny %q conflicts with DRM metadata", path)
		}
	}
	if dir, err := p.resolveHost(ctx, "/dev/dri"); err != nil {
		return err
	} else if dir != "/dev/dri" {
		return fmt.Errorf("unexpected DRM directory %q", dir)
	}
	var found bool
	var unavailable error
	for minor := uint32(128); minor < 192; minor++ {
		path := fmt.Sprintf("/dev/dri/renderD%d", minor)
		info, err := p.inspection.lstat(ctx, p.host(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		fp, err := fingerprintHostInfo(info)
		if err != nil {
			return err
		}
		if fp.mode&fs.ModeCharDevice == 0 || fp.rdev != unix.Mkdev(226, minor) {
			return fmt.Errorf("%s is not the expected DRM render device", path)
		}
		if err := unix.Access(p.host(path), unix.R_OK|unix.W_OK); err != nil {
			unavailable = fmt.Errorf("cannot access %s for reading and writing: %w", path, err)
			continue
		}
		if err := p.addRenderNode(ctx, minor); err != nil {
			if errors.Is(err, errNonPCI) {
				unavailable = fmt.Errorf("%s: %w", path, err)
				continue
			}
			return fmt.Errorf("%s: %w", path, err)
		}
		found = true
	}
	if !found {
		if unavailable != nil {
			return fmt.Errorf("no usable PCI DRM render device: %w", unavailable)
		}
		return errors.New("no DRM render device found at /dev/dri/renderD*")
	}
	return nil
}

// libdrm checks device/drm, reads the PCI subsystem symlink and identifies
// the PCI slot and IDs through individual sysfs attributes. Rebuild just that
// view, never binding a PCI directory (which also contains config and BARs).
func (p *mountPlanner) addRenderNode(ctx context.Context, minor uint32) error {
	name := fmt.Sprintf("renderD%d", minor)
	path := "/dev/dri/" + name
	char := fmt.Sprintf("/sys/dev/char/226:%d", minor)
	render, err := p.resolveHost(ctx, char)
	if err != nil {
		return err
	}
	if !mountContains("/sys/devices", render) || !strings.HasSuffix(render, "/drm/"+name) {
		return fmt.Errorf("unexpected DRM sysfs target %q for %s", render, char)
	}
	pci := filepath.Dir(filepath.Dir(render))
	subsystem, err := p.resolveHost(ctx, pci+"/subsystem")
	if err != nil {
		return err
	}
	if subsystem != "/sys/bus/pci" {
		return fmt.Errorf("%w (subsystem %q)", errNonPCI, subsystem)
	}
	device := char + "/device"
	p.plan.filesystem = append(p.plan.filesystem,
		filesystemOperation{kind: filesystemRenderNode, source: p.host(path), dest: path},
		filesystemOperation{kind: filesystemSymlink, source: subsystem, dest: device + "/subsystem"},
		filesystemOperation{kind: filesystemSymlink, source: "../..", dest: device + "/drm/" + name},
	)
	bindAttribute := func(source, dest string) error {
		source = p.host(source)
		info, err := p.inspection.lstat(ctx, source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid sysfs attribute %q", source)
		}
		p.plan.filesystem = append(p.plan.filesystem, filesystemOperation{kind: filesystemBind, source: source, dest: dest})
		return nil
	}
	for _, attr := range []string{"uevent", "vendor", "device", "revision", "subsystem_vendor", "subsystem_device"} {
		if err := bindAttribute(pci+"/"+attr, device+"/"+attr); err != nil {
			return err
		}
	}
	return bindAttribute(render+"/uevent", char+"/uevent")
}
