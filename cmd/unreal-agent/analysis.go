package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func analysisExtensionRead(reader *analysis.TreeReader) func(context.Context, *host.Session, time.Time, []viewer.Row, viewer.AnalysisView) (jsontext.Value, error) {
	return func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (jsontext.Value, error) {
		data, err := reader.Read(ctx, owner.ID, now, rows, owner.ChildModelProgress)
		if err != nil {
			return nil, err
		}
		return json.Marshal(data.Screen(view))
	}
}

func analysisExtensionExport(reader *analysis.TreeReader) func(context.Context, *host.Session, time.Time, []viewer.Row) (jsontext.Value, error) {
	return func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row) (jsontext.Value, error) {
		data, err := reader.ReadExport(ctx, owner.ID, now, rows, owner.ChildModelProgress)
		if err != nil {
			return nil, err
		}
		return json.Marshal(data.Export())
	}
}

func remoteAnalysisScreen(remote viewer.Remote) func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (analysis.TreeData, error) {
		raw, err := remote.ReadAnalysis(ctx, now, rows, view)
		return decodeAnalysis(remote, raw, err, false)
	}
}

func remoteAnalysisExport(remote viewer.Remote) func(context.Context, time.Time, []viewer.Row) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row) (analysis.TreeData, error) {
		raw, err := remote.ReadAnalysisExport(ctx, now, rows)
		return decodeAnalysis(remote, raw, err, true)
	}
}

func decodeAnalysis(remote viewer.Remote, raw jsontext.Value, err error, export bool) (analysis.TreeData, error) {
	if err != nil {
		return analysis.TreeData{}, err
	}
	var data analysis.TreeData
	if err := json.Unmarshal(raw, &data); err != nil || data.Report.Session != remote.ParentID || data.Report.Tree == nil || !export && data.Report.Dashboard == nil {
		return analysis.TreeData{}, &viewer.ExtensionError{Code: "invalid_reply"}
	}
	return data, nil
}
