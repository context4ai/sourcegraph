package control

import "testing"

func TestDatabaseName(t *testing.T) {
	for uri, want := range map[string]string{
		"mongodb://localhost:27017":                     DefaultDatabase,
		"mongodb://localhost:27017/":                    DefaultDatabase,
		"mongodb://localhost:27017/?replicaSet=rs0":     DefaultDatabase,
		"mongodb://u:p@db.example:27017/team_sg":        "team_sg",
		"mongodb+srv://cluster.example/sourcegraph?w=1": "sourcegraph",
	} {
		if got, err := DatabaseName(uri); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", uri, got, err, want)
		}
	}
	for _, uri := range []string{"postgres://localhost/x", "mongodb://", "mongodb://localhost/a/b", "mongodb://localhost/a.b"} {
		if _, err := DatabaseName(uri); err == nil {
			t.Errorf("%s accepted", uri)
		}
	}
}
