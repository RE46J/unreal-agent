package tui

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func analysisTestExtension(h *host.Host, directory string) viewer.ExtensionHandler {
	handler := viewer.NewExtensionHandler(h, directory)
	reader := analysis.NewTreeReader(directory)
	handler.AnalysisRead = func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (jsontext.Value, error) {
		data, err := reader.Read(ctx, owner.ID, now, rows, owner.ChildModelProgress)
		if err != nil {
			return nil, err
		}
		return json.Marshal(data.Screen(view))
	}
	handler.AnalysisExport = func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row) (jsontext.Value, error) {
		data, err := reader.Read(ctx, owner.ID, now, rows, owner.ChildModelProgress)
		if err != nil {
			return nil, err
		}
		return json.Marshal(data.Export())
	}
	return handler
}

func analysisTestScreen(call func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (jsontext.Value, error)) func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (analysis.TreeData, error) {
		raw, err := call(ctx, now, rows, view)
		if err != nil {
			return analysis.TreeData{}, err
		}
		var data analysis.TreeData
		err = json.Unmarshal(raw, &data)
		return data, err
	}
}

func analysisTestRemote(call func(context.Context, time.Time, []viewer.Row) (jsontext.Value, error)) func(context.Context, time.Time, []viewer.Row) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row) (analysis.TreeData, error) {
		raw, err := call(ctx, now, rows)
		if err != nil {
			return analysis.TreeData{}, err
		}
		var data analysis.TreeData
		err = json.Unmarshal(raw, &data)
		return data, err
	}
}
