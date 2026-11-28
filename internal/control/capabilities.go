package control

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Capability is one check of the server features the coordination protocol
// relies on: $currentDate renewals and literal time conditions (MongoDB 4.0).
type Capability struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// ProbeCapabilities writes and removes one scratch document in
// sourcegraph_probe. It never touches application collections.
func (m *Mongo) ProbeCapabilities(ctx context.Context) []Capability {
	var out []Capability
	add := func(name string, ok bool, detail string) {
		out = append(out, Capability{Name: name, OK: ok, Detail: detail})
	}
	var info bson.M
	if e := m.client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); e != nil {
		add("build_info", false, e.Error())
	} else {
		add("build_info", true, fmt.Sprint(info["version"]))
	}
	c := m.db.Collection("sourcegraph_probe")
	id := "capabilities-" + NewID()
	defer c.DeleteOne(context.Background(), bson.M{"_id": id})
	var doc struct {
		Now time.Time `bson:"now"`
	}
	before := time.Now()
	e := c.FindOneAndUpdate(ctx, bson.M{"_id": id}, bson.M{"$currentDate": bson.M{"now": true}, "$set": bson.M{"lease": time.Now().Add(time.Minute)}}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&doc)
	after := time.Now()
	if e != nil {
		add("current_date_upsert", false, e.Error())
		return out
	}
	local := before.Add(after.Sub(before) / 2)
	add("current_date_upsert", true, fmt.Sprintf("db_minus_local_ms=%d rtt_ms=%d", doc.Now.Sub(local).Milliseconds(), after.Sub(before).Milliseconds()))
	r, e := c.UpdateOne(ctx, bson.M{"_id": id, "now": bson.M{"$lt": doc.Now.Add(time.Second)}}, bson.M{"$currentDate": bson.M{"now": true}, "$inc": bson.M{"n": 1}})
	add("literal_time_condition", e == nil && r.MatchedCount == 1, matched(r, e))
	rr, e := c.ReplaceOne(ctx, bson.M{"_id": id, "lease": bson.M{"$gt": doc.Now}}, bson.M{"_id": id, "lease": time.Now().Add(time.Minute)})
	add("replace_with_time_condition", e == nil && rr.MatchedCount == 1, matched(rr, e))
	res, e := c.UpdateMany(ctx, bson.M{"_id": id}, bson.M{"$currentDate": bson.M{"renewed_at": true}})
	add("update_many_current_date", e == nil && res.MatchedCount == 1, matched(res, e))
	return out
}

func errText(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

func matched(r interface{}, e error) string {
	if e != nil {
		return e.Error()
	}
	if u, ok := r.(*mongo.UpdateResult); ok && u != nil {
		return fmt.Sprintf("matched=%d", u.MatchedCount)
	}
	return ""
}
