package keycrypt

import "time"

func (t *Transit) SetClock(now func() time.Time) { t.now = now }

func (h *Health) SetClock(now func() time.Time) { h.now = now }

var SysHealthStatus = sysHealthStatus
