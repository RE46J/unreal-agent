package viewer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
)

type analysisPage struct {
	Analysis      jsontext.Value `json:",omitzero"`
	AnalysisChunk []byte         `json:",omitzero"`
	AnalysisFinal bool           `json:",omitzero"`
	Error         string         `json:",omitzero"`
}

// Leave room for the base64 envelope (including the final flag) and newline
// inside the existing per-frame cap. Base64 encodes three bytes as four.
const analysisChunkSize = (maxExtensionReply - len(`{"AnalysisChunk":"","AnalysisFinal":true}`) - 1) / 4 * 3

func writeAnalysisPages(w http.ResponseWriter, report jsontext.Value) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	encoder := jsontext.NewEncoder(w)
	for len(report) != 0 {
		n := min(len(report), analysisChunkSize)
		offset := encoder.OutputOffset()
		if err := json.MarshalEncode(encoder, analysisPage{AnalysisChunk: report[:n], AnalysisFinal: n == len(report)}); err != nil {
			return
		}
		// A single value can flush in multiple writes. Count the whole page.
		gateway.ObserveExtensionFrame(encoder.OutputOffset() - offset)
		report = report[n:]
	}
}

// AnalysisView identifies one analysis sheet. Raw selects the events sheet
// instead of the wall-clock breakdown when View is Time.
type AnalysisView struct {
	// Snapshot lets the terminal use one observation time across sheets.
	Snapshot bool   `json:",omitzero"`
	View     string `json:",omitzero"`
	Raw      bool   `json:",omitzero"`
}

// ReadAnalysis reads the selected screen rooted at this authenticated Session.
func (r Remote) ReadAnalysis(ctx context.Context, now time.Time, rows []Row, view AnalysisView) (jsontext.Value, error) {
	// Runtime only affects active children and the wall clock. Only Agents
	// displays a child's live last-activity timestamp.
	switch {
	case view.Snapshot, view.View == "Agents":
		// A shared snapshot needs the same live hints on whichever sheet
		// comes first. analysisRequest transmits only ID, runtime and time.
	case view.View == "Overview", view.View == "Time" && !view.Raw:
		projected := make([]Row, len(rows))
		for i, row := range rows {
			projected[i] = Row{ID: row.ID, Runtime: row.Runtime}
		}
		rows = projected
	default:
		rows = nil
	}
	q := r.analysisRequest("analyze_tree", now, rows)
	q.AnalysisView = view
	data, err := r.readAnalysis(ctx, q)
	// Older hosts reject new fields. An oversized set of live hints may
	// still fit in the original single-sheet request. Retry only that read.
	if e, ok := errors.AsType[*ExtensionError](err); ok && e.Code == "invalid_request" && view.Snapshot {
		view.Snapshot = false
		return r.ReadAnalysis(ctx, now, rows, view)
	}
	return data, err
}

// ReadAnalysisExport reads the export report rooted at this authenticated Session.
func (r Remote) ReadAnalysisExport(ctx context.Context, now time.Time, rows []Row) (jsontext.Value, error) {
	return r.readAnalysis(ctx, r.analysisRequest("analyze_export", now, rows))
}

// A large reply contains byte slices of one report, never separate observations.
func (r Remote) readAnalysis(ctx context.Context, q extensionRequest) (jsontext.Value, error) {
	if r.CallPages == nil {
		return nil, ErrUnavailable
	}
	request, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	if q.Snapshot && len(request) > maxExtensionRequest {
		return nil, &ExtensionError{Code: "invalid_request"}
	}
	invalid := &ExtensionError{Code: "invalid_reply"}
	var report jsontext.Value
	var complete, chunked bool
	if err := r.CallPages(ctx, request, func(data jsontext.Value) error {
		if len(data) > maxExtensionReply {
			return &ExtensionError{Code: "reply_too_large"}
		}
		var page analysisPage
		if complete || json.Unmarshal(data, &page, json.RejectUnknownMembers(true)) != nil {
			return invalid
		}
		switch {
		case len(page.Analysis) != 0 && !chunked && len(page.AnalysisChunk) == 0 && !page.AnalysisFinal && page.Error == "":
			report, complete = page.Analysis, true
		case len(page.AnalysisChunk) != 0 && len(page.Analysis) == 0 && page.Error == "":
			if !chunked {
				report = page.AnalysisChunk
			} else {
				report = append(report, page.AnalysisChunk...)
			}
			chunked, complete = true, page.AnalysisFinal
		case page.Error != "" && !chunked && len(page.Analysis) == 0 && len(page.AnalysisChunk) == 0 && !page.AnalysisFinal:
			return &ExtensionError{Code: page.Error}
		default:
			return invalid
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !complete || (chunked && !report.IsValid()) {
		return nil, invalid
	}
	return report, nil
}
