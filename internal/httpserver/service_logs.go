package httpserver

// serviceLogsPath lets administrators read the service log files of every
// instance (warnings and errors by default) without a shell on the hosts.
const serviceLogsPath = Prefix + "/api/admin/v1/logs"

var serviceLogParameters = map[string]bool{"hours": true, "level": true, "limit": true, "msg": true, "category": true, "contains": true}
