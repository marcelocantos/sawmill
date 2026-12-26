// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package watcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/fdusage"
)

// fsnotify's kqueue directory watches open files on the backend thread,
// before application code can admit them or account for them. Here every
// open belongs to a serialized, budgeted batch, even during tree growth.
var descriptorAdmission sync.Mutex

type vnode struct {
	fd       int
	path     string
	parent   *vnode
	children map[string]*vnode // non-nil for a directory
}

type kqueueWatch struct {
	owner    *Watcher
	queue    int
	root     *vnode
	byFD     map[int]*vnode
	headroom int // valid only while descriptorAdmission is held
	measure  func() (int, error)
}

func startBackend(w *Watcher) (*watchBackend, error) {
	return startKqueue(w, fdusage.WatchHeadroom)
}

func startKqueue(w *Watcher, measure func() (int, error)) (*watchBackend, error) {
	descriptorAdmission.Lock()
	defer descriptorAdmission.Unlock()

	headroom, err := measure()
	if err != nil {
		return nil, fmt.Errorf("measure watch headroom: %w", err)
	}
	const queueAndWakePipe = 3
	if headroom < queueAndWakePipe+1 {
		return nil, ErrDescriptorBudget
	}
	queue, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(queue)
	k := &kqueueWatch{owner: w, queue: queue, byFD: make(map[int]*vnode), headroom: headroom - queueAndWakePipe, measure: measure}
	var pipe [2]int
	if err := unix.Pipe(pipe[:]); err != nil {
		return nil, errors.Join(err, unix.Close(queue))
	}
	unix.CloseOnExec(pipe[0])
	unix.CloseOnExec(pipe[1])
	cleanup := func() error {
		k.remove(k.root, nil)
		return errors.Join(unix.Close(pipe[0]), unix.Close(queue))
	}

	var wake unix.Kevent_t
	unix.SetKevent(&wake, pipe[0], unix.EVFILT_READ, unix.EV_ADD)
	if _, err = unix.Kevent(queue, []unix.Kevent_t{wake}, nil, nil); err == nil {
		k.root, err = k.add(nil, w.root, w.root, true)
	}
	if err == nil {
		err = k.scan(k.root, nil)
	}
	if err != nil {
		return nil, errors.Join(err, unix.Close(pipe[1]), cleanup())
	}

	events := make(chan fsnotify.Event)
	errs := make(chan error, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(events)
		defer close(errs)
		if err := k.run(pipe[0], events, stop); err != nil {
			errs <- err
		}
	}()
	return &watchBackend{events: events, errors: errs, close: func() error {
		close(stop)
		err := unix.Close(pipe[1]) // wakes the blocked kevent
		<-done
		return errors.Join(err, cleanup())
	}}, nil
}

func (k *kqueueWatch) add(parent *vnode, name, path string, dir bool) (*vnode, error) {
	if k.headroom <= 0 {
		return nil, fmt.Errorf("%w at %s", ErrDescriptorBudget, path)
	}
	at := unix.AT_FDCWD
	if parent != nil {
		at = parent.fd
	}
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
	if dir {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(at, name, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("opening watch for %s: %w", path, err)
	}
	var change unix.Kevent_t
	unix.SetKevent(&change, fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	change.Fflags = unix.NOTE_WRITE | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE
	if _, err := unix.Kevent(k.queue, []unix.Kevent_t{change}, nil, nil); err != nil {
		return nil, errors.Join(fmt.Errorf("registering watch for %s: %w", path, err), unix.Close(fd))
	}
	n := &vnode{fd: fd, path: path, parent: parent}
	if dir {
		n.children = make(map[string]*vnode)
	}
	k.byFD[fd] = n
	if parent != nil {
		parent.children[name] = n
	}
	k.headroom--
	return n, nil
}

// remove closes every descendant too. The kernel drops registrations when
// their descriptors close. Keep the path index and fd index in step.
func (k *kqueueWatch) remove(n *vnode, events *[]fsnotify.Event) {
	if n == nil {
		return
	}
	for _, child := range n.children {
		k.remove(child, events)
	}
	delete(k.byFD, n.fd)
	if n.parent != nil {
		delete(n.parent.children, filepath.Base(n.path))
	}
	_ = unix.Close(n.fd)
	if events != nil && n.children == nil {
		*events = append(*events, fsnotify.Event{Name: n.path, Op: fsnotify.Remove})
	}
}

// scan enrolls new entries under a single directory. Descend only into new
// directories, and only through descriptors already opened without symlinks.
func (k *kqueueWatch) scan(n *vnode, events *[]fsnotify.Event) error {
	fd, err := unix.Openat(n.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("reading watch directory %s: %w", n.path, err)
	}
	file := os.NewFile(uintptr(fd), n.path)
	entries, err := file.ReadDir(-1)
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("reading watch directory %s: %w", n.path, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if n.children[name] != nil {
			continue
		}
		path := filepath.Join(n.path, name)
		dir := entry.IsDir()
		if dir {
			if !k.owner.shouldWatchDir(path) {
				continue
			}
		} else if !entry.Type().IsRegular() || !k.owner.relevantName(path) {
			continue
		}
		child, err := k.add(n, name, path, dir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			continue // the listed entry disappeared or was replaced
		}
		if errors.Is(err, os.ErrPermission) && !dir && adapters.ForExtension(strings.TrimPrefix(filepath.Ext(name), ".")) == nil {
			continue // this file cannot contribute source to the index
		}
		if err != nil {
			return err
		}
		if dir {
			if err := k.scan(child, events); err != nil {
				return err
			}
		} else if events != nil {
			*events = append(*events, fsnotify.Event{Name: path, Op: fsnotify.Create})
		}
	}
	return nil
}

func (k *kqueueWatch) run(wake int, out chan<- fsnotify.Event, stop <-chan struct{}) error {
	var changes [128]unix.Kevent_t
	for {
		n, err := unix.Kevent(k.queue, nil, changes[:], nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading kqueue: %w", err)
		}

		var events []fsnotify.Event
		rescan := make(map[*vnode]bool)
		// Drop old registrations before any fd can be reused, then enroll
		// the new paths. A moved subtree frees all its slots at once.
		for _, change := range changes[:n] {
			fd := int(change.Ident)
			if fd == wake {
				return nil
			}
			if change.Flags&unix.EV_ERROR != 0 {
				return fmt.Errorf("kqueue event: %w", unix.Errno(change.Data))
			}
			v := k.byFD[fd]
			if v == nil {
				continue
			}
			switch {
			case change.Fflags&(unix.NOTE_RENAME|unix.NOTE_DELETE|unix.NOTE_REVOKE) != 0:
				if v.parent == nil {
					return fmt.Errorf("watch root moved or removed: %s", v.path)
				}
				rescan[v.parent] = true // includes atomic replacement of a file
				k.remove(v, &events)
			case change.Fflags&unix.NOTE_WRITE != 0:
				if v.children != nil {
					rescan[v] = true
				} else {
					events = append(events, fsnotify.Event{Name: v.path, Op: fsnotify.Write})
				}
			}
		}

		if len(rescan) > 0 {
			if err := k.grow(rescan, &events); err != nil {
				return err
			}
		}
		for _, event := range events {
			select {
			case out <- event:
			case <-stop:
				return nil
			}
		}
	}
}

func (k *kqueueWatch) grow(dirs map[*vnode]bool, events *[]fsnotify.Event) error {
	descriptorAdmission.Lock()
	defer descriptorAdmission.Unlock()
	headroom, err := k.measure()
	if err != nil {
		return fmt.Errorf("measure watch headroom: %w", err)
	}
	k.headroom = headroom
	for dir := range dirs {
		if k.byFD[dir.fd] == dir {
			if err := k.scan(dir, events); err != nil {
				return err
			}
		}
	}
	return nil
}
