package agent

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// ErrRefused is returned by Run when the coordinator refused this
// machine's certificate: the machine was revoked, or its certificate
// expired. The agent cannot recover from that by itself.
var ErrRefused = errors.New("the coordinator refused this machine's certificate")

// RefusedError says why the coordinator refused the machine.
type RefusedError struct {
	Expired  bool      // the certificate's validity had ended
	NotAfter time.Time // when the certificate expired
	Detail   string    // what the coordinator said
}

func (e *RefusedError) Error() string {
	if e.Expired {
		return fmt.Sprintf("%v: its certificate expired at %s (%s)", ErrRefused, e.NotAfter.Format(time.RFC3339), e.Detail)
	}
	return fmt.Sprintf("%v: the machine was revoked or is no longer known (%s)", ErrRefused, e.Detail)
}

func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// statusError is an HTTP answer the coordinator made.
type statusError struct{ code int }

func (e statusError) Error() string { return fmt.Sprintf("coordinator answered %d", e.code) }

// refusalAlerts are the TLS alerts by which a server refuses a client
// certificate.
var refusalAlerts = map[string]bool{
	"tls: bad certificate": true, "tls: revoked certificate": true, "tls: expired certificate": true,
	"tls: unknown certificate": true, "tls: unknown certificate authority": true,
	"tls: access denied": true, "tls: certificate required": true,
}

// refusal reports whether err is the coordinator refusing this machine (as
// opposed to the coordinator being unreachable), and why. The coordinator
// was authenticated by its pinned certificate before any of these answers
// could arrive, so they are its own.
func (a *Agent) refusal(err error) (*RefusedError, bool) {
	detail := ""
	var op *net.OpError
	var se statusError
	switch {
	case errors.As(err, &op) && op.Op == "remote error" && op.Err != nil && refusalAlerts[op.Err.Error()]:
		detail = op.Err.Error()
	case errors.As(err, &se) && (se.code == http.StatusUnauthorized || se.code == http.StatusForbidden):
		detail = se.Error()
	default:
		return nil, false
	}
	exp := a.CertExpiry()
	return &RefusedError{Expired: !exp.IsZero() && time.Now().After(exp), NotAfter: exp, Detail: detail}, true
}

// refuse stops everything at once after a refusal: engines first (they
// hold the memory), then the run.
func (a *Agent) refuse(r *RefusedError) {
	a.refuseOnce.Do(func() {
		a.mu.Lock()
		a.refused = r
		engines := a.engines
		a.engines = map[string]*engine{}
		a.mu.Unlock()
		for _, e := range engines {
			e.cancel()
		}
		for _, e := range engines {
			<-e.done
		}
		what := "this machine was revoked by the coordinator (or is no longer known to it)"
		if r.Expired {
			what = "this machine's certificate expired at " + r.NotAfter.Format(time.RFC3339) + " and could not be renewed"
		}
		a.log.Error("agent: "+what+"; engines stopped, exiting. To serve again, ask an admin for a new invite "+
			"(songbird machines invite) and run songbird agent join with it", "coordinator_said", r.Detail)
		if a.stopRun != nil {
			a.stopRun()
		}
	})
}

// unreachable unloads every model once the coordinator has been out of
// reach for the grace period: it has moved the work elsewhere by then, and
// the memory belongs to the machine's owner. The heartbeat keeps trying, and
// models come back when the coordinator asks for them again.
func (a *Agent) unreachable(since time.Time, err error) {
	if time.Since(since) < a.o.UnreachableGrace {
		return
	}
	a.mu.Lock()
	engines := a.engines
	a.engines = map[string]*engine{}
	a.mu.Unlock()
	if len(engines) == 0 {
		return
	}
	for _, e := range engines {
		e.cancel()
	}
	a.log.Warn("agent: coordinator unreachable; models unloaded, still trying", "for", time.Since(since).Round(time.Second),
		"grace", a.o.UnreachableGrace, "error", err)
}
