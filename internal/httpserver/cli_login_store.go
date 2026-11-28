package httpserver

import (
	"context"
	"errors"
	"time"

	"github.com/context4ai/sourcegraph/internal/sqlstore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// cliFlowsCollection holds pending command-line sign-in requests (MongoDB).
const cliFlowsCollection = "sourcegraph_oauth_flows"

var errCLIFlowMissing = errors.New("sign-in request not found")

// cliFlowStore keeps command-line sign-in requests until they are collected,
// declined or expire.
type cliFlowStore interface {
	insert(context.Context, cliLoginFlow) error
	byID(context.Context, string) (cliLoginFlow, error)
	pendingByCode(context.Context, string) (cliLoginFlow, error)
	// collect removes an approved request; false when it was not approved
	// (or someone else collected it).
	collect(context.Context, string) (bool, error)
	remove(context.Context, string) error
	// decide moves a pending request to state; false when it was decided.
	decide(ctx context.Context, id, state, user string) (bool, error)
}

type mongoCLIFlows struct{ c *mongo.Collection }

func (m mongoCLIFlows) insert(ctx context.Context, f cliLoginFlow) error {
	_, err := m.c.InsertOne(ctx, f)
	return err
}
func (m mongoCLIFlows) find(ctx context.Context, filter bson.M) (cliLoginFlow, error) {
	var f cliLoginFlow
	err := m.c.FindOne(ctx, filter).Decode(&f)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = errCLIFlowMissing
	}
	return f, err
}
func (m mongoCLIFlows) byID(ctx context.Context, id string) (cliLoginFlow, error) {
	return m.find(ctx, bson.M{"_id": id, "kind": "cli"})
}
func (m mongoCLIFlows) pendingByCode(ctx context.Context, code string) (cliLoginFlow, error) {
	return m.find(ctx, bson.M{"kind": "cli", "user_code": code, "state": "pending"})
}
func (m mongoCLIFlows) collect(ctx context.Context, id string) (bool, error) {
	res, err := m.c.DeleteOne(ctx, bson.M{"_id": id, "state": "approved"})
	return err == nil && res.DeletedCount == 1, err
}
func (m mongoCLIFlows) remove(ctx context.Context, id string) error {
	_, err := m.c.DeleteOne(ctx, bson.M{"_id": id})
	return err
}
func (m mongoCLIFlows) decide(ctx context.Context, id, state, user string) (bool, error) {
	set := bson.M{"state": state}
	if user != "" {
		set["user_id"] = user
	}
	res, err := m.c.UpdateOne(ctx, bson.M{"_id": id, "state": "pending"}, bson.M{"$set": set})
	return err == nil && res.MatchedCount == 1, err
}

// sqlCLIFlows keeps requests as documents; a second document maps the user
// code to its request.
type sqlCLIFlows struct{ db *sqlstore.DB }

const cliFlowNS, cliCodeNS = "cli_login", "cli_login_code"

type cliCodeRef struct {
	ID      string    `bson:"id"`
	Expires time.Time `bson:"expires_at"`
}

func (s sqlCLIFlows) insert(ctx context.Context, f cliLoginFlow) error {
	return s.db.Write(ctx, func(t *sqlstore.Tx) error {
		if err := t.Put(cliFlowNS, f.ID, f); err != nil {
			return err
		}
		return t.Put(cliCodeNS, f.UserCode, cliCodeRef{f.ID, f.Expires})
	})
}
func (s sqlCLIFlows) byID(ctx context.Context, id string) (cliLoginFlow, error) {
	var f cliLoginFlow
	err := s.db.Get(ctx, cliFlowNS, id, &f)
	if errors.Is(err, sqlstore.Missing) {
		err = errCLIFlowMissing
	}
	return f, err
}
func (s sqlCLIFlows) pendingByCode(ctx context.Context, code string) (cliLoginFlow, error) {
	var ref cliCodeRef
	if err := s.db.Get(ctx, cliCodeNS, code, &ref); errors.Is(err, sqlstore.Missing) {
		return cliLoginFlow{}, errCLIFlowMissing
	} else if err != nil {
		return cliLoginFlow{}, err
	}
	f, err := s.byID(ctx, ref.ID)
	if err == nil && f.State != "pending" {
		err = errCLIFlowMissing
	}
	return f, err
}
func (s sqlCLIFlows) collect(ctx context.Context, id string) (bool, error) {
	collected := false
	err := s.db.Write(ctx, func(t *sqlstore.Tx) error {
		var f cliLoginFlow
		if err := t.Get(cliFlowNS, id, &f); err != nil || f.State != "approved" {
			if errors.Is(err, sqlstore.Missing) {
				err = nil
			}
			return err
		}
		collected = true
		if err := t.Delete(cliCodeNS, f.UserCode); err != nil {
			return err
		}
		return t.Delete(cliFlowNS, id)
	})
	return collected, err
}
func (s sqlCLIFlows) remove(ctx context.Context, id string) error {
	return s.db.Write(ctx, func(t *sqlstore.Tx) error {
		var f cliLoginFlow
		if err := t.Get(cliFlowNS, id, &f); err != nil {
			if errors.Is(err, sqlstore.Missing) {
				return nil
			}
			return err
		}
		if err := t.Delete(cliCodeNS, f.UserCode); err != nil {
			return err
		}
		return t.Delete(cliFlowNS, id)
	})
}
func (s sqlCLIFlows) decide(ctx context.Context, id, state, user string) (bool, error) {
	decided := false
	err := s.db.Write(ctx, func(t *sqlstore.Tx) error {
		var f cliLoginFlow
		if err := t.Get(cliFlowNS, id, &f); err != nil || f.State != "pending" {
			if errors.Is(err, sqlstore.Missing) {
				err = nil
			}
			return err
		}
		f.State, f.UserID, decided = state, user, true
		return t.Put(cliFlowNS, id, f)
	})
	return decided, err
}

// EnsureCLIFlowIndex lets MongoDB remove expired sign-in requests.
func EnsureCLIFlowIndex(ctx context.Context, db *mongo.Database) error {
	_, err := db.Collection(cliFlowsCollection).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("oauth_flow_expiry").SetExpireAfterSeconds(0)})
	return err
}
