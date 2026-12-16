package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/nagayon-935/mping/internal/stats"
)

const routeDiscoveryFailed = "Route discovery failed: "

// maxHostWidth returns the widest target display name or header, plus padding.
func maxHostWidth(header string, targets []*stats.TargetStats) int {
	w := runewidth.StringWidth(header)
	for _, t := range targets {
		if cur := runewidth.StringWidth(t.DisplayName()); cur > w {
			w = cur
		}
	}
	return w + 2
}

// logStatusChangeIfNeeded checks lastStatuses[key] against newStatus and, if
// it changed, appends a log line. It always
// records newStatus under key afterward (a no-op for the initial ""/
// "Checking..." placeholder status). subject builds the line's subject and
// runs only when a change is logged, keeping formatting off the per-tick
// path. Shared by the port and HTTP monitor panes.
func logStatusChangeIfNeeded(lastStatuses map[string]string, key, newStatus string, colorTag func(string) string,
	subject func() string, log func(string)) {
	if lastStatuses == nil || newStatus == "" || newStatus == "Checking..." {
		return
	}
	if prev, seen := lastStatuses[key]; seen && prev != newStatus && log != nil {
		// "[15:04:05] subject: prev → new", the same time stamp as every other
		// Log line.
		log(fmt.Sprintf("[%s] %s %s → %s%s[-]",
			time.Now().Format(logTimeLayout), subject(), prev, colorTag(newStatus), newStatus))
	}
	lastStatuses[key] = newStatus
}

// renderTracerouteTable builds the route pane in path mode (-T): one row per
// target with its discovered hops. Narrow panes drop the Hops and Init TTL
// columns.
func renderTracerouteTable(targets []*stats.TargetStats, availW int) string {
	hostColW := maxHostWidth("Host", targets)
	hopsColW := len("Hops") + 2
	initTTLColW := len("Init TTL") + 2
	fullRouteW := availW - hostColW - hopsColW - initTTLColW - 5
	compact := fullRouteW < minRouteContentWidth+2

	cols := []boxColumn{{header: "Host", width: hostColW}}
	routeW := fullRouteW
	if compact {
		const minRouteW = len("Route") + 2
		hostColW = min(hostColW, availW-3-minRouteW)
		if hostColW < 2 {
			return truncateToDisplayWidth(monitorTooNarrow, availW)
		}
		cols[0].width = hostColW
		routeW = availW - hostColW - 3
	} else {
		cols = append(cols,
			boxColumn{header: "Hops", width: hopsColW, rightAlign: true},
			boxColumn{header: "Init TTL", width: initTTLColW, rightAlign: true})
	}
	routeContentW := routeW - 2
	widestRoute := len("Route")

	var groups [][][]boxCell
	for _, t := range targets {
		view := t.GetViewWindow(0)
		route, hopCount := hopLabels(view.MTRHops), fmt.Sprint(len(view.MTRHops))
		if len(route) == 0 {
			hopCount = "-"
			if view.MTRError == "" && view.MeasurementState != stats.StateDisconnected {
				route = []string{routePlaceholder(view.MeasurementState)}
			}
		}
		var routeLines []string
		if view.MTRError != "" {
			routeLines = strings.Split(runewidth.Wrap(routeDiscoveryFailed+view.MTRError, routeContentW), "\n")
		}
		routeLines = append(routeLines, wrapHops(route, routeContentW)...)
		if view.MTRFlapCount > 0 {
			routeLines = append(routeLines, fmt.Sprintf("[FLAP %d times %s]", view.MTRFlapCount, view.MTRLastFlapAt.Format(logTimeLayout)))
		}
		if view.MeasurementState == stats.StateDisconnected {
			routeLines = append(routeLines, "[disconnected]")
		}
		// Host, hop count and initial TTL go on the first line only.
		first := []string{view.Host}
		if !compact {
			first = append(first, hopCount, inferInitialTTL(view.LastTTL))
		}
		rows := make([][]boxCell, len(routeLines))
		for i, line := range routeLines {
			widestRoute = max(widestRoute, runewidth.StringWidth(line))
			row := make([]boxCell, len(cols)+1)
			if i == 0 {
				copy(row, plainCells(first...))
			}
			row[len(cols)] = boxCell{text: line}
			rows[i] = row
		}
		groups = append(groups, rows)
	}

	cols = append(cols, boxColumn{header: "Route", width: min(widestRoute, routeContentW) + 2})
	var sb strings.Builder
	writeBoxTable(&sb, cols, groups, "")
	return sb.String()
}

// renderPortMonitorTable builds the port monitor table string. Narrow panes
// show only Target, Port, Status and Last. It also detects status changes
// and appends log messages; detection runs before layout so a too-narrow
// pane still tracks them.
func renderPortMonitorTable(targets []*stats.TargetStats, availW int, lastPortStatuses map[string]string, log func(string)) string {
	views := collectPortViews(targets, lastPortStatuses, log)
	all := portMonitorColumns(views, min(maxHostWidth("Target", targets), maxPortTargetW))
	cols, boxCols := fitMonitorColumns(all, "Target", availW)
	if len(cols) == 0 {
		return truncateToDisplayWidth(monitorTooNarrow, availW)
	}
	var sb strings.Builder
	writeBoxTable(&sb, boxCols, portMonitorRows(views, cols), "Waiting for results...")
	return sb.String()
}

// wellKnownServices maps a port number to its protocol -> service name.
var wellKnownServices = map[int]map[string]string{
	20:    {"tcp": "FTP-Data"},
	21:    {"tcp": "FTP"},
	22:    {"tcp": "SSH"},
	23:    {"tcp": "Telnet"},
	25:    {"tcp": "SMTP"},
	53:    {"tcp": "DNS", "udp": "DNS"},
	67:    {"udp": "DHCP"},
	68:    {"udp": "DHCP"},
	80:    {"tcp": "HTTP"},
	110:   {"tcp": "POP3"},
	123:   {"udp": "NTP"},
	143:   {"tcp": "IMAP"},
	161:   {"udp": "SNMP"},
	389:   {"tcp": "LDAP"},
	443:   {"tcp": "HTTPS"},
	445:   {"tcp": "SMB"},
	465:   {"tcp": "SMTPS"},
	514:   {"udp": "Syslog"},
	587:   {"tcp": "SMTP"},
	636:   {"tcp": "LDAPS"},
	993:   {"tcp": "IMAPS"},
	995:   {"tcp": "POP3S"},
	1433:  {"tcp": "MSSQL"},
	1521:  {"tcp": "Oracle"},
	2181:  {"tcp": "ZooKeeper"},
	3306:  {"tcp": "MySQL"},
	3389:  {"tcp": "RDP"},
	5432:  {"tcp": "PostgreSQL"},
	5672:  {"tcp": "AMQP"},
	5900:  {"tcp": "VNC"},
	6379:  {"tcp": "Redis"},
	8080:  {"tcp": "HTTP-Alt"},
	8443:  {"tcp": "HTTPS-Alt"},
	9200:  {"tcp": "Elasticsearch"},
	9300:  {"tcp": "Elasticsearch"},
	11211: {"tcp": "Memcached", "udp": "Memcached"},
	27017: {"tcp": "MongoDB"},
}

// portServiceName returns the well-known service name for port/protocol, or
// "Unknown" when there's no match.
func portServiceName(port int, protocol string) string {
	if protos, ok := wellKnownServices[port]; ok {
		if name, ok := protos[protocol]; ok {
			return name
		}
	}
	return "Unknown"
}
