package service

import (
	"context"
	"strconv"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/wasmplugin"
)

// PluginRead is an HTTP read that ran plugins. Both additions are omitted when
// empty, so a read whose plugins added nothing encodes exactly as the file.
type PluginRead struct {
	gitstore.File
	Attachments       []ReadAttachment `json:",omitempty"`
	PluginDiagnostics []ReadDiagnostic `json:",omitempty"`
}
type ReadAttachment struct {
	Plugin string
	Text   string
	// Batch: a whole-invocation supplement rather than one about this file.
	Batch bool `json:",omitempty"`
}
type ReadDiagnostic struct {
	Code    string
	Message string
}

// Same budget as the MCP diagnostics block.
const readDiagnosticsBudget = 16384

// ReadHTTP serves POST /v1/repo/read. Without plugin fields it is Read; with
// them it runs the MCP read enhancement (ReadWithPlugins) unchanged.
func (s *Service) ReadHTTP(ctx context.Context, name string, q contract.PluginReadRequest) (any, error) {
	read := contract.ReadRequest{Revision: q.Revision, Path: q.Path, StartLine: q.StartLine, EndLine: q.EndLine}
	if q.PluginMode != "" && q.PluginMode != "off" && q.PluginMode != "auto" {
		return nil, contract.Fail("INVALID_PLUGINS", "PluginMode must be off or auto.", 400)
	}
	var plugins []wasmplugin.Request
	if q.Plugins != nil {
		plugins = make([]wasmplugin.Request, 0, len(*q.Plugins))
		for _, p := range *q.Plugins {
			plugins = append(plugins, wasmplugin.Request{Name: p.Name, Args: p.Args})
		}
		if e := validatePlugins(plugins); e != nil {
			return nil, e
		}
	}
	if (q.Plugins == nil && q.PluginMode != "auto") || (q.Plugins != nil && len(plugins) == 0) {
		return s.Read(ctx, name, read)
	}
	enhanced, e := s.ReadWithPlugins(ctx, name, read, plugins)
	if e != nil {
		return nil, e
	}
	return pluginRead(enhanced.Result.(gitstore.File), enhanced), nil
}

// pluginRead keeps the MCP order: plugin selection, root, attachments array.
func pluginRead(file gitstore.File, enhanced EnhancedRead) any {
	out := PluginRead{File: file}
	for _, a := range enhanced.Attachments {
		out.Attachments = append(out.Attachments, ReadAttachment{Plugin: a.Plugin, Text: a.Text, Batch: a.ItemID == ""})
	}
	used := 0
	for i, issue := range enhanced.Issues {
		if used+len(issue.Code)+len(issue.Message) > readDiagnosticsBudget {
			out.PluginDiagnostics = append(out.PluginDiagnostics, ReadDiagnostic{Code: "PLUGIN_DIAGNOSTICS_OMITTED", Message: "Additional diagnostics omitted: " + strconv.Itoa(len(enhanced.Issues)-i)})
			break
		}
		used += len(issue.Code) + len(issue.Message)
		out.PluginDiagnostics = append(out.PluginDiagnostics, ReadDiagnostic{Code: issue.Code, Message: issue.Message})
	}
	if out.Attachments == nil && out.PluginDiagnostics == nil {
		return file
	}
	return out
}
