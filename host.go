// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exzerolog"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
)

// eventPrefix marks status lines on stdout so the parent can tell them apart
// from anything a library prints.
const eventPrefix = "@oncemsg "

// How long the command loop waits for one bridge to finish starting before it
// moves on to the next command. Startup normally takes well under a second;
// a bridge that hangs (homeserver unreachable) must not block the others.
const startWait = 30 * time.Second

type hostEvent struct {
	Event   string `json:"event"` // host_ready | starting | running | stopped | failed
	ID      string `json:"id,omitempty"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

type command struct {
	Op     string `json:"op"` // start | stop
	ID     string `json:"id"`
	Config string `json:"config,omitempty"`
}

var outMu sync.Mutex

func emit(ev hostEvent) {
	b, _ := json.Marshal(ev)
	outMu.Lock()
	defer outMu.Unlock()
	_, _ = os.Stdout.Write(append(append([]byte(eventPrefix), b...), '\n'))
}

type slot struct {
	id      string
	m       *mxmain.BridgeMain
	started chan struct{} // closed when Start returned (or panicked)
}

type host struct {
	log    zerolog.Logger
	baseUA string
	// Only touched from the command loop goroutine.
	slots map[string]*slot
}

func runHost(args []string) int {
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, NoColor: true, TimeFormat: time.RFC3339}).
		With().Timestamp().Str("component", "bridge-host").Logger()
	h := &host{log: log, baseUA: mautrix.DefaultUserAgent, slots: map[string]*slot{}}

	var initial []command
	control := false
	for _, a := range args {
		switch {
		case a == "--control":
			control = true
		case strings.Contains(a, "="):
			id, cfg, _ := strings.Cut(a, "=")
			initial = append(initial, command{Op: "start", ID: id, Config: cfg})
		default:
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n\n", a)
			usage()
			return 2
		}
	}

	cmds := make(chan command, 64)
	for _, c := range initial {
		cmds <- c
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	stdinClosed := make(chan struct{})
	if control {
		go func() {
			sc := bufio.NewScanner(os.Stdin)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var c command
				if err := json.Unmarshal([]byte(line), &c); err != nil {
					log.Warn().Err(err).Str("line", line).Msg("Ignoring malformed control command")
					continue
				}
				cmds <- c
			}
			close(stdinClosed)
		}()
	}

	log.Info().Strs("networks", networkIDs()).Bool("control", control).Msg("Bridge host started")
	emit(hostEvent{Event: "host_ready"})
	for {
		select {
		case c := <-cmds:
			h.handle(c)
		case s := <-sig:
			log.Info().Str("signal", s.String()).Msg("Shutting down")
			h.stopAll()
			return 0
		case <-stdinClosed:
			log.Info().Msg("Control channel closed (parent exited), shutting down")
			h.stopAll()
			return 0
		}
	}
}

func (h *host) handle(c command) {
	switch c.Op {
	case "start":
		h.start(c.ID, c.Config)
	case "stop":
		h.stop(c.ID)
	default:
		h.log.Warn().Str("op", c.Op).Msg("Unknown control op")
	}
}

func (h *host) start(id, cfgPath string) {
	n, ok := networks[id]
	if !ok {
		emit(hostEvent{Event: "failed", ID: id, Error: "network not compiled into this host"})
		return
	}
	if cfgPath == "" {
		emit(hostEvent{Event: "failed", ID: id, Error: "no config path"})
		return
	}
	if _, running := h.slots[id]; running {
		h.stop(id) // start on a running bridge means restart
	}
	emit(hostEvent{Event: "starting", ID: id})
	h.log.Info().Str("bridge", id).Str("config", cfgPath).Msg("Starting bridge")

	s := &slot{id: id, started: make(chan struct{})}
	// LoadConfig/Init run synchronously: they are quick and any fatal config
	// error (which calls os.Exit) is then unambiguously attributable to `id`
	// because it is the only bridge in the "starting" state.
	if err := h.initBridge(s, n, cfgPath); err != nil {
		emit(hostEvent{Event: "failed", ID: id, Error: err.Error()})
		return
	}
	h.slots[id] = s
	go func() {
		defer close(s.started)
		defer func() {
			if r := recover(); r != nil {
				h.log.Error().Str("bridge", id).Any("panic", r).Msg("Bridge panicked while starting")
				emit(hostEvent{Event: "failed", ID: id, Error: fmt.Sprintf("panic: %v", r)})
			}
		}()
		s.m.Start()
		emit(hostEvent{Event: "running", ID: id, Version: s.m.Version})
		h.log.Info().Str("bridge", id).Str("version", s.m.Version).Msg("Bridge running")
	}()
	select {
	case <-s.started:
	case <-time.After(startWait):
		h.log.Warn().Str("bridge", id).Msg("Bridge is slow to start, continuing with other commands")
	}
}

func (h *host) initBridge(s *slot, n *network, cfgPath string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic during init: %v", r)
		}
		// Init points the process-wide zerolog defaults at this bridge's
		// logger; point them back at the host log so stray global logging
		// does not end up in whichever bridge happened to start last.
		exzerolog.SetupDefaults(&h.log)
	}()
	// InitVersion prepends to the global user agent; start from the base each time.
	mautrix.DefaultUserAgent = h.baseUA
	m := n.build()
	m.ConfigPath = cfgPath
	m.SaveConfig = true
	m.LoadConfig()
	m.Init()
	s.m = m
	return nil
}

func (h *host) stop(id string) {
	s, ok := h.slots[id]
	if !ok {
		emit(hostEvent{Event: "stopped", ID: id})
		return
	}
	delete(h.slots, id)
	h.log.Info().Str("bridge", id).Msg("Stopping bridge")
	stopSlot(h.log, s)
	emit(hostEvent{Event: "stopped", ID: id})
}

func stopSlot(log zerolog.Logger, s *slot) {
	select {
	case <-s.started:
	case <-time.After(10 * time.Second):
		log.Warn().Str("bridge", s.id).Msg("Bridge still starting, stopping it anyway")
	}
	defer func() {
		if r := recover(); r != nil {
			log.Error().Str("bridge", s.id).Any("panic", r).Msg("Bridge panicked while stopping")
		}
	}()
	s.m.Stop()
}

func (h *host) stopAll() {
	var wg sync.WaitGroup
	for id, s := range h.slots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stopSlot(h.log, s)
			emit(hostEvent{Event: "stopped", ID: id})
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		h.log.Warn().Msg("Timed out waiting for bridges to stop")
	}
	h.slots = map[string]*slot{}
}
