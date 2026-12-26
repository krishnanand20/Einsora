package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
)

// errAway means libvirt couldn't be reached: it's stopped, or being restarted or updated. Its VMs
// carry on without it.
var errAway = errors.New("can't reach libvirt")

// hypervisor is what the driver needs of libvirt. Removing something that isn't there succeeds;
// anything else about a missing object is errNotFound.
type hypervisor interface {
	// check reports why this machine can't run the driver's VMs, if it can't.
	check(ctx context.Context) error

	// domains lists this installation's VMs: those whose names start with prefix.
	domains(ctx context.Context, prefix string) ([]domainInfo, error)
	domain(ctx context.Context, id uuid.UUID) (domainInfo, error)
	startDomain(ctx context.Context, xml string) error // defines it, replacing its definition, and starts it
	shutdownDomain(ctx context.Context, id uuid.UUID) error
	destroyDomain(ctx context.Context, id uuid.UUID) error // turns it off
	resumeDomain(ctx context.Context, id uuid.UUID) error
	undefineDomain(ctx context.Context, id uuid.UUID) error

	startNetwork(ctx context.Context, name, xml string) error // defines it, replacing its definition, and starts it
	removeNetwork(ctx context.Context, name string) error
	defineFilter(ctx context.Context, xml string) error // also applies it to running VMs

	preparePool(ctx context.Context) error
	poolFree(ctx context.Context) (uint64, error)
	volume(ctx context.Context, name string) (path string, err error)
	createVolume(ctx context.Context, name, xml string) (path string, err error)
	upload(ctx context.Context, name string, r io.Reader, size int64) error
	removeVolume(ctx context.Context, name string) error

	close()
}

var errNotFound = errors.New("not found in libvirt")

// power is whether a VM runs.
type power int

const (
	powerOff power = iota
	powerOn
	powerPausedDiskFull // QEMU stopped it because this machine's disk is full
	powerPaused         // by someone on this machine
)

// domainInfo is one VM as libvirt has it.
type domainInfo struct {
	id      uuid.UUID
	name    string
	power   power
	clean   bool   // off because it shut down or was turned off, rather than crashed
	attempt int64  // from its metadata; 0 if it isn't there
	cid     uint32 // its vsock address while it runs
}

// conn is one connection to libvirt, made when it's needed and again after it's lost.
type conn struct {
	socket string
	mu     sync.Mutex
	lv     *golibvirt.Libvirt
	raw    net.Conn
}

// connectTimeout bounds connecting to a socket on this machine.
const connectTimeout = 10 * time.Second

// dialer hands go-libvirt a connection that this package can close, since its calls take no context.
type dialer struct{ c net.Conn }

func (d dialer) Dial() (net.Conn, error) { return d.c, nil }

func (c *conn) get(ctx context.Context) (*golibvirt.Libvirt, net.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lv != nil && c.lv.IsConnected() {
		return c.lv, c.raw, nil
	}
	c.drop()
	raw, err := (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errAway, err)
	}
	// A daemon that accepts and then says nothing must not hang the driver.
	stuck := time.AfterFunc(connectTimeout, func() { _ = raw.Close() })
	defer stuck.Stop()
	lv := golibvirt.NewWithDialer(dialer{raw})
	if err := lv.ConnectToURI(golibvirt.QEMUSystem); err != nil {
		_ = raw.Close()
		return nil, nil, fmt.Errorf("%w: %w", errAway, err)
	}
	c.lv, c.raw = lv, raw
	return lv, raw, nil
}

// drop closes the connection. Call with c.mu held.
func (c *conn) drop() {
	if c.raw != nil {
		_ = c.raw.Close()
	}
	c.lv, c.raw = nil, nil
}

func (c *conn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

// call runs f, giving up when ctx ends. A call that's merely cancelled is left to finish by itself,
// since others share the connection; one that timed out means libvirt is stuck, so the connection
// is closed, which ends every call on it, and the next call makes a new one.
func call[T any](ctx context.Context, c *conn, f func(*golibvirt.Libvirt) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil { // too late to say anything about libvirt
		return zero, err
	}
	lv, raw, err := c.get(ctx)
	if err != nil {
		return zero, err
	}
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := f(lv)
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		if r.err != nil && (!lv.IsConnected() || lost(r.err)) { // it was stopped or restarted meanwhile
			return zero, fmt.Errorf("%w: %w", errAway, r.err)
		}
		return r.v, notFound(r.err)
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_ = raw.Close()
		}
		return zero, ctx.Err()
	}
}

// lost reports whether err is go-libvirt's for a connection that ended during a call, which it can
// return a moment before it says the connection is gone.
func lost(err error) bool {
	var broken *net.OpError
	return errors.Is(err, golibvirt.ErrInterrupted) || errors.Is(err, syscall.EINVAL) || errors.As(err, &broken)
}

func do(ctx context.Context, c *conn, f func(*golibvirt.Libvirt) error) error {
	_, err := call(ctx, c, func(lv *golibvirt.Libvirt) (struct{}, error) { return struct{}{}, f(lv) })
	return err
}

// notFound makes libvirt's several "no such object" errors one.
func notFound(err error) error {
	if is(err, golibvirt.ErrNoDomain, golibvirt.ErrNoNetwork, golibvirt.ErrNoStoragePool, golibvirt.ErrNoStorageVol, golibvirt.ErrNoNwfilter) {
		return fmt.Errorf("%w: %w", errNotFound, err)
	}
	return err
}

func is(err error, codes ...golibvirt.ErrorNumber) bool {
	var e golibvirt.Error
	if !errors.As(err, &e) {
		return false
	}
	for _, code := range codes {
		if e.Code == uint32(code) { //nolint:gosec // libvirt's error numbers are small and positive
			return true
		}
	}
	return false
}

// ignore treats some of libvirt's errors as success: the thing asked for is already so.
func ignore(err error, codes ...golibvirt.ErrorNumber) error {
	if is(err, codes...) {
		return nil
	}
	return err
}

// check needs KVM, never emulation, and vsock.
func (c *conn) check(ctx context.Context) error {
	caps, err := call(ctx, c, func(lv *golibvirt.Libvirt) (string, error) {
		return lv.ConnectGetDomainCapabilities(nil, nil, nil, golibvirt.OptString{"kvm"}, 0)
	})
	if err != nil {
		return fmt.Errorf("KVM isn't available through libvirt: %w", err)
	}
	if _, err := os.Stat("/dev/vhost-vsock"); err != nil {
		return errors.New("this machine has no /dev/vhost-vsock: load the kernel's vhost_vsock module")
	}
	return checkCapabilities(caps)
}

func checkCapabilities(raw string) error {
	var caps struct {
		Domain  string `xml:"domain"`
		Devices struct {
			VSock struct {
				Supported string `xml:"supported,attr"`
			} `xml:"vsock"`
		} `xml:"devices"`
	}
	if err := xml.Unmarshal([]byte(raw), &caps); err != nil {
		return fmt.Errorf("read libvirt's capabilities: %w", err)
	}
	if caps.Domain != "kvm" {
		return errors.New("libvirt can't use KVM on this machine")
	}
	if caps.Devices.VSock.Supported == "no" { // versions that don't say support it
		return errors.New("this machine's QEMU has no vsock")
	}
	return nil
}

func (c *conn) domains(ctx context.Context, prefix string) ([]domainInfo, error) {
	return call(ctx, c, func(lv *golibvirt.Libvirt) ([]domainInfo, error) {
		all, _, err := lv.ConnectListAllDomains(1, 0)
		if err != nil {
			return nil, err
		}
		var out []domainInfo
		for _, d := range all {
			if !strings.HasPrefix(d.Name, prefix) {
				continue
			}
			info, err := describe(lv, d)
			if errors.Is(notFound(err), errNotFound) {
				continue // removed since it was listed
			}
			if err != nil {
				return nil, err
			}
			out = append(out, info)
		}
		return out, nil
	})
}

func (c *conn) domain(ctx context.Context, id uuid.UUID) (domainInfo, error) {
	return call(ctx, c, func(lv *golibvirt.Libvirt) (domainInfo, error) {
		d, err := lv.DomainLookupByUUID(golibvirt.UUID(id))
		if err != nil {
			return domainInfo{}, err
		}
		return describe(lv, d)
	})
}

func describe(lv *golibvirt.Libvirt, d golibvirt.Domain) (domainInfo, error) {
	state, reason, err := lv.DomainGetState(d, 0)
	if err != nil {
		return domainInfo{}, err
	}
	raw, err := lv.DomainGetXMLDesc(d, 0)
	if err != nil {
		return domainInfo{}, err
	}
	info := domainInfo{id: uuid.UUID(d.UUID), name: d.Name}
	info.power, info.clean = powerOf(golibvirt.DomainState(state), reason)
	info.attempt, info.cid, err = readDomain(raw)
	return info, err
}

// powerOf reads libvirt's state. One that's shutting down is still on: it holds its memory.
func powerOf(state golibvirt.DomainState, reason int32) (power, bool) {
	switch state {
	case golibvirt.DomainShutoff:
		r := golibvirt.DomainShutoffReason(reason)
		return powerOff, r == golibvirt.DomainShutoffShutdown || r == golibvirt.DomainShutoffDestroyed
	case golibvirt.DomainCrashed:
		return powerOff, false
	case golibvirt.DomainPaused:
		if golibvirt.DomainPausedReason(reason) == golibvirt.DomainPausedIoerror {
			return powerPausedDiskFull, false
		}
		return powerPaused, false
	}
	return powerOn, false
}

// readDomain finds the attempt a domain was started for, and its vsock address while it runs.
func readDomain(raw string) (attempt int64, cid uint32, err error) {
	var d struct {
		Metadata struct {
			Workload struct {
				Attempt int64 `xml:"attempt,attr"`
			} `xml:"https://einsora.com/libvirt/1 workload"`
		} `xml:"metadata"`
		Devices struct {
			VSock struct {
				CID struct {
					Address uint32 `xml:"address,attr"`
				} `xml:"cid"`
			} `xml:"vsock"`
		} `xml:"devices"`
	}
	if err := xml.Unmarshal([]byte(raw), &d); err != nil {
		return 0, 0, fmt.Errorf("read a VM's definition: %w", err)
	}
	return d.Metadata.Workload.Attempt, d.Devices.VSock.CID.Address, nil
}

func (c *conn) startDomain(ctx context.Context, xml string) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		d, err := lv.DomainDefineXMLFlags(xml, golibvirt.DomainDefineValidate)
		if err != nil {
			return fmt.Errorf("define the VM: %w", err)
		}
		// A fresh boot, never the memory a host saved when it shut down, which would bring back an
		// older definition with it.
		if _, err := lv.DomainCreateWithFlags(d, uint32(golibvirt.DomainStartForceBoot)); err != nil {
			return fmt.Errorf("start the VM: %w", err)
		}
		return nil
	})
}

// onDomain does f to a VM; one that's gone, or already off, needs nothing done.
func (c *conn) onDomain(ctx context.Context, id uuid.UUID, f func(*golibvirt.Libvirt, golibvirt.Domain) error) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		d, err := lv.DomainLookupByUUID(golibvirt.UUID(id))
		if err == nil {
			err = f(lv, d)
		}
		return ignore(err, golibvirt.ErrNoDomain, golibvirt.ErrOperationInvalid)
	})
}

func (c *conn) shutdownDomain(ctx context.Context, id uuid.UUID) error {
	return c.onDomain(ctx, id, func(lv *golibvirt.Libvirt, d golibvirt.Domain) error { return lv.DomainShutdownFlags(d, 0) })
}

func (c *conn) destroyDomain(ctx context.Context, id uuid.UUID) error {
	return c.onDomain(ctx, id, func(lv *golibvirt.Libvirt, d golibvirt.Domain) error { return lv.DomainDestroyFlags(d, 0) })
}

func (c *conn) resumeDomain(ctx context.Context, id uuid.UUID) error {
	return c.onDomain(ctx, id, func(lv *golibvirt.Libvirt, d golibvirt.Domain) error { return lv.DomainResume(d) })
}

func (c *conn) undefineDomain(ctx context.Context, id uuid.UUID) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		d, err := lv.DomainLookupByUUID(golibvirt.UUID(id))
		if err == nil {
			err = lv.DomainUndefineFlags(d, golibvirt.DomainUndefineNvram|golibvirt.DomainUndefineManagedSave|
				golibvirt.DomainUndefineSnapshotsMetadata|golibvirt.DomainUndefineCheckpointsMetadata)
		}
		return ignore(err, golibvirt.ErrNoDomain)
	})
}

func (c *conn) startNetwork(ctx context.Context, name, xml string) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		if err := removeNetwork(lv, name); err != nil {
			return err
		}
		n, err := lv.NetworkDefineXML(xml)
		if err != nil {
			return fmt.Errorf("define the VM's network: %w", err)
		}
		if err := lv.NetworkCreate(n); err != nil {
			_ = lv.NetworkUndefine(n)
			return fmt.Errorf("start the VM's network: %w", err)
		}
		return nil
	})
}

func (c *conn) removeNetwork(ctx context.Context, name string) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error { return removeNetwork(lv, name) })
}

func removeNetwork(lv *golibvirt.Libvirt, name string) error {
	n, err := lv.NetworkLookupByName(name)
	if err != nil {
		return ignore(err, golibvirt.ErrNoNetwork)
	}
	if err := ignore(lv.NetworkDestroy(n), golibvirt.ErrOperationInvalid, golibvirt.ErrNoNetwork); err != nil {
		return err
	}
	return ignore(lv.NetworkUndefine(n), golibvirt.ErrNoNetwork)
}

func (c *conn) defineFilter(ctx context.Context, xml string) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		_, err := lv.NwfilterDefineXML(xml)
		return err
	})
}

// preparePool makes sure the pool exists and is started, now and when the machine starts. One an
// operator defined, on another disk for example, is used as it is.
func (c *conn) preparePool(ctx context.Context) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		_, err := lv.StoragePoolLookupByName(poolName)
		if is(err, golibvirt.ErrNoStoragePool) {
			var pool golibvirt.StoragePool
			if pool, err = lv.StoragePoolDefineXML(poolXML(), 0); err == nil {
				err = lv.StoragePoolBuild(pool, golibvirt.StoragePoolBuildNew)
			}
			if err == nil {
				err = lv.StoragePoolSetAutostart(pool, 1)
			}
		}
		if err != nil {
			return fmt.Errorf("prepare the storage pool: %w", err)
		}
		_, err = startedPool(lv)
		return err
	})
}

// startedPool is the pool, started if it isn't: after a restart of the machine, an operator's may
// not be, and nothing in it can be read or removed until it is.
func startedPool(lv *golibvirt.Libvirt) (golibvirt.StoragePool, error) {
	pool, err := lv.StoragePoolLookupByName(poolName)
	if err != nil {
		return pool, err
	}
	active, err := lv.StoragePoolIsActive(pool)
	if err != nil || active == 1 {
		return pool, err
	}
	if err := lv.StoragePoolCreate(pool, golibvirt.StoragePoolCreateNormal); ignore(err, golibvirt.ErrOperationInvalid) != nil {
		return pool, fmt.Errorf("start the storage pool: %w", err)
	}
	return pool, nil
}

func (c *conn) poolFree(ctx context.Context) (uint64, error) {
	return call(ctx, c, func(lv *golibvirt.Libvirt) (uint64, error) {
		pool, err := startedPool(lv)
		if err != nil {
			return 0, err
		}
		// Its numbers are from the last refresh. libvirt refuses one while a volume is being made or
		// filled, as for another VM; then the last numbers have to do.
		_ = lv.StoragePoolRefresh(pool, 0)
		_, _, _, free, err := lv.StoragePoolGetInfo(pool)
		return free, err
	})
}

func volume(lv *golibvirt.Libvirt, name string) (golibvirt.StorageVol, error) {
	pool, err := startedPool(lv)
	if err != nil {
		return golibvirt.StorageVol{}, err
	}
	return lv.StorageVolLookupByName(pool, name)
}

func (c *conn) volume(ctx context.Context, name string) (string, error) {
	return call(ctx, c, func(lv *golibvirt.Libvirt) (string, error) {
		vol, err := volume(lv, name)
		if err != nil {
			return "", err
		}
		return lv.StorageVolGetPath(vol)
	})
}

func (c *conn) createVolume(ctx context.Context, name, xml string) (string, error) {
	return call(ctx, c, func(lv *golibvirt.Libvirt) (string, error) {
		pool, err := startedPool(lv)
		if err != nil {
			return "", err
		}
		vol, err := lv.StorageVolCreateXML(pool, xml, 0)
		if err != nil {
			return "", fmt.Errorf("create volume %s: %w", name, err)
		}
		return lv.StorageVolGetPath(vol)
	})
}

// upload fills a volume, on a connection of its own: it can take minutes, and closing the connection
// is the only way to end one that's cancelled.
func (c *conn) upload(ctx context.Context, name string, r io.Reader, size int64) error {
	own := &conn{socket: c.socket}
	defer own.close()
	_, raw, err := own.get(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	return do(ctx, own, func(lv *golibvirt.Libvirt) error {
		vol, err := volume(lv, name)
		if err != nil {
			return err
		}
		if err := lv.StorageVolUpload(vol, r, 0, uint64(size), 0); err != nil { //nolint:gosec // a file's size
			return fmt.Errorf("upload volume %s: %w", name, err)
		}
		return nil
	})
}

func (c *conn) removeVolume(ctx context.Context, name string) error {
	return do(ctx, c, func(lv *golibvirt.Libvirt) error {
		vol, err := volume(lv, name)
		if err == nil {
			err = lv.StorageVolDelete(vol, 0)
		}
		return ignore(err, golibvirt.ErrNoStorageVol, golibvirt.ErrNoStoragePool)
	})
}
