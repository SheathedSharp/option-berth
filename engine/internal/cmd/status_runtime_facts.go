package cmd

import "github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"

func runtimeRunRunning(run rpc.RunRecord) *bool {
	switch run.Status {
	case "running", "starting":
		value := true
		return &value
	case "exited":
		value := false
		return &value
	}
	return nil
}

func runtimeObservationUnknown(doc statusDocument) bool {
	return doc.Observation != nil && (doc.Observation.State != "observable" || doc.Observation.Narrow())
}

func runtimeRunFacts(doc statusDocument) []rpc.RunRecord {
	exits := doc.attentionExits
	if exits == nil {
		exits = doc.Exits
	}
	return append(append([]rpc.RunRecord(nil), doc.Runs...), exits...)
}
