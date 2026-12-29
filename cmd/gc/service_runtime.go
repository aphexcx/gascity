package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

type serviceRuntime struct {
	cr *CityRuntime
}

var _ workspacesvc.RuntimeContext = (*serviceRuntime)(nil)

func (rt *serviceRuntime) CityPath() string {
	return rt.cr.cityPath
}

func (rt *serviceRuntime) CityName() string {
	return rt.cr.cityName
}

func (rt *serviceRuntime) PublicationStorePath() string {
	return supervisor.PublicationsPath(rt.cr.cityPath)
}

func (rt *serviceRuntime) Config() *config.City {
	rt.cr.serviceStateMu.RLock()
	defer rt.cr.serviceStateMu.RUnlock()
	return rt.cr.cfg
}

func (rt *serviceRuntime) PublicationConfig() supervisor.PublicationConfig {
	rt.cr.serviceStateMu.RLock()
	defer rt.cr.serviceStateMu.RUnlock()
	return rt.cr.publication
}

func (rt *serviceRuntime) SessionProvider() runtime.Provider {
	rt.cr.serviceStateMu.RLock()
	defer rt.cr.serviceStateMu.RUnlock()
	return rt.cr.sp
}

func (rt *serviceRuntime) BeadStore(rig string) beads.Store {
	// controllerState is installed before the runtime loop starts and is not
	// swapped afterward, so reading the pointer here is race-free.
	if rt.cr.cs != nil {
		return rt.cr.cs.BeadStore(rig)
	}
	cfg := rt.Config()
	if cfg == nil {
		return nil
	}
	for _, candidate := range cfg.Rigs {
		if candidate.Name != rig {
			continue
		}
		store, err := openStoreAtForCity(candidate.Path, rt.cr.cityPath)
		if err != nil {
			return nil
		}
		return store
	}
	return nil
}

func (rt *serviceRuntime) Poke() {
	if rt.cr.pokeCh == nil {
		return
	}
	select {
	case rt.cr.pokeCh <- struct{}{}:
	default:
	}
}

// LogWriter is the city runtime's own output. Under a supervisor in the
// foreground that is the terminal and supervisor.log, where the standard logger
// writes to the terminal alone.
func (rt *serviceRuntime) LogWriter() io.Writer {
	return rt.cr.stderr
}

// RaiseAlarm mails the alarm to [session] park_alert_to. Without a recipient or
// a mail provider the alarm stays in the supervisor's log and in the service's
// status, where the manager has put it.
func (rt *serviceRuntime) RaiseAlarm(alarm workspacesvc.Alarm) error {
	cfg := rt.Config()
	if cfg == nil || rt.cr.cs == nil {
		return nil
	}
	to := strings.TrimSpace(cfg.Session.ParkAlertTo)
	provider := rt.cr.cs.MailProvider("")
	if to == "" || provider == nil {
		return nil
	}
	since := alarm.Since.UTC().Format(time.RFC3339)
	subject := fmt.Sprintf("Service %s has not been ready since %s", alarm.ServiceName, since)
	body := fmt.Sprintf("Workspace service %s has not been ready since %s.\n\n"+
		"Last reason: %s\n\n"+
		"Its state now: gc service doctor %s\n"+
		"A fresh process: gc service restart %s\n",
		alarm.ServiceName, since, alarm.Reason, alarm.ServiceName, alarm.ServiceName)
	if sender, ok := provider.(mail.DedupSender); ok {
		// A send can fail after the message was stored. The next try finds it.
		key := fmt.Sprintf("service-alarm:%s:%s", alarm.ServiceName, alarm.Since.UTC().Format(time.RFC3339Nano))
		_, _, err := sender.SendDedupedIncludingArchived(workStartMailSender, to, subject, body, key)
		return err
	}
	_, err := provider.Send(workStartMailSender, to, subject, body)
	return err
}
