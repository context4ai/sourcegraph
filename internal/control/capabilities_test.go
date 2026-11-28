package control

import (
	"context"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestProbeCapabilitiesOnMongo40(t *testing.T) {
	uri := os.Getenv("SOURCEGRAPH_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SOURCEGRAPH_TEST_MONGO_URI not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect(ctx)
	db := c.Database("capabilities_test")
	defer db.Drop(ctx)
	m := &Mongo{client: c, db: db, collection: db.Collection("sourcegraph_repositories")}
	for _, r := range m.ProbeCapabilities(ctx) {
		if !r.OK {
			t.Errorf("%s: %s", r.Name, r.Detail)
		}
	}
}
