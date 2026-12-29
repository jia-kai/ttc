package references

import "encoding/json"

func snapshotVisitor(visit func(string) error) func(map[string]json.RawMessage) (bool, error) {
	return func(state map[string]json.RawMessage) (bool, error) {
		var id string
		if err := json.Unmarshal(state["hash"], &id); err != nil {
			return false, err
		}
		return false, visit(id)
	}
}

// Snapshots visits the snapshot IDs of a selected file_changed event's paths.
func Snapshots(paths []byte, visit func(id string) error) error {
	m := Mapper{Snapshot: snapshotVisitor(visit)}
	_, err := m.paths(paths)
	return err
}
