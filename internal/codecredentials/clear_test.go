package codecredentials

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Clear removes every record one by one (some MongoDB deployments refuse an unfiltered delete).
func TestMongoStoreClear(t *testing.T) {
	uri := os.Getenv("SOURCEGRAPH_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SOURCEGRAPH_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database(fmt.Sprintf("clear_test_%d", time.Now().UnixNano()))
	defer db.Drop(ctx)
	s := MongoStore{Collection: db.Collection("credentials")}
	for _, id := range []string{"a", "b", "c"} {
		if err = s.Save(ctx, Record{ID: id, Revision: 1, Updated: time.Now()}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Collection.CountDocuments(ctx, bson.M{}); n != 0 {
		t.Fatalf("%d records left", n)
	}
}
