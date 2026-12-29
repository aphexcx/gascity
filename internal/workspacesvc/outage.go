package workspacesvc

import (
	"fmt"
	"time"
)

// serviceAlarmAfter is how long a proxy_process service may go without being
// ready before its alarm is raised. At the default patrol interval that is
// about ten starts that failed, and more than a slow first start needs.
const serviceAlarmAfter = 5 * time.Minute

// Alarm says that a service has not been ready for serviceAlarmAfter or more.
type Alarm struct {
	ServiceName string
	// Since is the first pass that found the service not ready.
	Since time.Time
	// Reason is why it was not ready when the alarm was raised.
	Reason string
}

// outage is a time in which a service is not ready although it should be.
type outage struct {
	since time.Time
	// raised is set once the alarm is in the log and in the service's status.
	raised bool
	// told is set while the runtime has, or is being given, the alarm.
	told bool
}

// endOutage ends the service's outage, if it has one. The caller holds mu.
func (m *Manager) endOutage(name string, now time.Time) {
	if o := m.outages[name]; o != nil && o.raised {
		m.log.Printf("workspacesvc: service %s is ready again after %s", name, now.Sub(o.since).Round(time.Second))
	}
	delete(m.outages, name)
}

// observeOutages starts the services' outages after a pass, and returns the
// alarms that are due. An outage ends when the manager publishes the service as
// ready (publish). A service that is being restarted, or that a Close ended,
// starts none.
func (m *Manager) observeOutages(now time.Time) []Alarm {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name := range m.outages {
		if _, ok := m.entries[name]; !ok {
			delete(m.outages, name)
		}
	}
	var due []Alarm
	for name, e := range m.entries {
		if e.spec.KindOrDefault() != "proxy_process" || e.restart != nil {
			continue
		}
		if e.status.LocalState == "ready" {
			continue
		}
		o := m.outages[name]
		if o == nil {
			o = &outage{since: now}
			m.outages[name] = o
		}
		if o.told || now.Sub(o.since) < serviceAlarmAfter {
			continue
		}
		if !o.raised {
			m.log.Printf("workspacesvc: ALARM: service %s: %s", name, notReadySince(o.since, e.status.Reason))
		}
		o.raised, o.told = true, true
		due = append(due, Alarm{ServiceName: name, Since: o.since, Reason: e.status.Reason})
	}
	return due
}

// tell hands the alarms to the runtime. One that it could not pass on is due
// again at the next pass.
func (m *Manager) tell(alarms []Alarm) {
	for _, alarm := range alarms {
		err := m.rt.RaiseAlarm(alarm)
		if err == nil {
			continue
		}
		m.log.Printf("workspacesvc: pass on the alarm of service %s: %v", alarm.ServiceName, err)
		m.mu.Lock()
		if o := m.outages[alarm.ServiceName]; o != nil && o.since.Equal(alarm.Since) {
			o.told = false
		}
		m.mu.Unlock()
	}
}

// shownStatus is the entry's status as List and Get return it: once the alarm
// is raised, the reason says since when. The caller holds mu.
func (m *Manager) shownStatus(e *entry) Status {
	status := e.status
	if o := m.outages[e.spec.Name]; o != nil && o.raised && status.LocalState != "ready" {
		status.Reason = notReadySince(o.since, status.Reason)
	}
	return status
}

func notReadySince(since time.Time, reason string) string {
	return fmt.Sprintf("not ready since %s: %s", since.UTC().Format(time.RFC3339), reason)
}
