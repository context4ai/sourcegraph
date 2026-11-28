package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	membersCollection = "sourcegraph_instances"
	leasesCollection  = "sourcegraph_leases"
	bucketsCollection = "sourcegraph_buckets"
	leaderID          = "leader"
	// Protocol is the coordination protocol version; only compatible members
	// take buckets or lead.
	Protocol = 1
	// LeaseMillis is the lease length on the database clock.
	LeaseMillis = 45000
)

const (
	ModeSingle = "single"
	ModeMulti  = "multi"
)

// Member is one running process (Pod + start). Expiry is database time.
type Member struct {
	ID       string    `bson:"_id" json:"id"`
	Pod      string    `bson:"pod" json:"pod"`
	Address  string    `bson:"address" json:"address,omitempty"`
	Canary   bool      `bson:"canary" json:"canary"`
	Desired  string    `bson:"desired_mode" json:"desired_mode"`
	Protocol int       `bson:"protocol" json:"protocol"`
	Revision string    `bson:"revision" json:"revision"`
	Started  time.Time `bson:"started_at" json:"started_at"`
	Renewed  time.Time `bson:"renewed_at" json:"renewed_at"`
	Draining bool      `bson:"draining" json:"draining"`
	// Left marks a graceful exit; the record stays for diagnosis.
	Left    bool `bson:"left" json:"left"`
	Buckets int  `bson:"buckets" json:"buckets"`
}

// Leader holds the leader lease and the effective coordination mode: both
// live in one document so a mode change can require a valid leadership.
type Leader struct {
	ID          string    `bson:"_id" json:"id"`
	Owner       string    `bson:"owner" json:"owner"`
	Term        int64     `bson:"term" json:"term"`
	Renewed     time.Time `bson:"renewed_at" json:"renewed_at"`
	Mode        string    `bson:"mode" json:"mode"`
	ModeEpoch   int64     `bson:"mode_epoch" json:"mode_epoch"`
	SingleOwner string    `bson:"single_owner" json:"single_owner"`
	ModeChanged time.Time `bson:"mode_changed_at" json:"mode_changed_at"`
	Rebalanced  time.Time `bson:"rebalanced_at" json:"rebalanced_at"`
}

// Bucket is the write authority for every repository in it.
type Bucket struct {
	ID         string    `bson:"_id" json:"id"`
	Owner      string    `bson:"owner" json:"owner"`
	OwnerEpoch int64     `bson:"owner_epoch" json:"owner_epoch"`
	Renewed    time.Time `bson:"renewed_at" json:"renewed_at"`
	Released   bool      `bson:"released" json:"released"`
	Target     string    `bson:"target" json:"target"`
	TargetTerm int64     `bson:"target_term" json:"target_term"`
	Seq        int64     `bson:"seq" json:"seq"`
}

// Store is the MongoDB side of the protocol.
type Store struct {
	db *mongo.Database
}

func NewStore(db *mongo.Database) *Store { return &Store{db: db} }

func (s *Store) members() *mongo.Collection { return s.db.Collection(membersCollection) }
func (s *Store) leases() *mongo.Collection  { return s.db.Collection(leasesCollection) }
func (s *Store) buckets() *mongo.Collection { return s.db.Collection(bucketsCollection) }

// Lease is the lease length; a lease is expired when its renewal time, set
// by the database ($currentDate), is older than database time minus Lease.
// MongoDB 4.0 has no $$NOW, so "now" is read from the
// database first (ServerTime) and used as a literal. Time only moves forward,
// so "renewed_at < T - Lease" with an earlier T can only under-report expiry.
// Holders never rely on time to write: every takeover increments a fence.
var Lease = LeaseMillis * time.Millisecond

func renewedNow() bson.M { return bson.M{"renewed_at": true} }

// EnsureBuckets creates the 256 bucket documents once; existing ones stay.
func (s *Store) EnsureBuckets(ctx context.Context) error {
	n, err := s.buckets().CountDocuments(ctx, bson.M{})
	if err != nil {
		return err
	}
	if n >= Buckets {
		return nil
	}
	docs := make([]interface{}, 0, Buckets)
	for b := 0; b < Buckets; b++ {
		docs = append(docs, Bucket{ID: BucketID(b)})
	}
	_, err = s.buckets().InsertMany(ctx, docs, options.InsertMany().SetOrdered(false))
	if err != nil && !allDuplicates(err) {
		return err
	}
	return nil
}

func allDuplicates(err error) bool {
	var bulk mongo.BulkWriteException
	if errors.As(err, &bulk) {
		for _, e := range bulk.WriteErrors {
			if e.Code != 11000 {
				return false
			}
		}
		return bulk.WriteConcernError == nil
	}
	return mongo.IsDuplicateKeyError(err)
}

// ServerTime returns the database clock: one $currentDate write to this
// instance's clock document, read back.
func (s *Store) ServerTime(ctx context.Context, me string) (time.Time, error) {
	var out struct {
		Now time.Time `bson:"now"`
	}
	err := s.leases().FindOneAndUpdate(ctx, bson.M{"_id": "clock:" + me}, bson.M{"$currentDate": bson.M{"now": true}}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&out)
	return out.Now, err
}

// Heartbeat upserts the member record with a database-time renewal and
// returns that time.
func (s *Store) Heartbeat(ctx context.Context, m Member) (time.Time, error) {
	set := bson.M{"pod": m.Pod, "address": m.Address, "canary": m.Canary, "desired_mode": m.Desired, "protocol": m.Protocol, "revision": m.Revision, "started_at": m.Started, "draining": m.Draining, "buckets": m.Buckets}
	var out Member
	err := s.members().FindOneAndUpdate(ctx, bson.M{"_id": m.ID}, bson.M{"$set": set, "$currentDate": renewedNow()}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&out)
	return out.Renewed, err
}

// Leave expires this member immediately (graceful stop).
func (s *Store) Leave(ctx context.Context, id string) error {
	_, err := s.members().UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"left": true, "draining": true, "buckets": 0}, "$currentDate": renewedNow()})
	return err
}

func (s *Store) Members(ctx context.Context) ([]Member, error) {
	c, err := s.members().Find(ctx, bson.M{})
	if err != nil {
		return nil, err
	}
	var out []Member
	err = c.All(ctx, &out)
	return out, err
}

// Live reports whether a renewal is still valid at database time now.
func Live(renewed, now time.Time) bool { return renewed.Add(Lease).After(now) }

// Alive reports whether a member is running and has not left.
func (m Member) Alive(now time.Time) bool { return !m.Left && Live(m.Renewed, now) }

// RemoveMembersRenewedBefore deletes long-expired member records.
func (s *Store) RemoveMembersRenewedBefore(ctx context.Context, before time.Time) ([]Member, error) {
	c, err := s.members().Find(ctx, bson.M{"renewed_at": bson.M{"$lt": before}})
	if err != nil {
		return nil, err
	}
	var gone []Member
	if err = c.All(ctx, &gone); err != nil {
		return nil, err
	}
	for _, m := range gone {
		if _, err = s.members().DeleteOne(ctx, bson.M{"_id": m.ID, "renewed_at": m.Renewed}); err != nil {
			return nil, err
		}
	}
	return gone, nil
}

// InitLeader creates the leader document on first start with the desired mode
// as the effective mode. It is a no-op when the document exists.
func (s *Store) InitLeader(ctx context.Context, mode string) error {
	_, err := s.leases().InsertOne(ctx, bson.M{"_id": leaderID, "owner": "", "term": int64(0), "renewed_at": time.Unix(0, 0).UTC(), "mode": mode, "mode_epoch": int64(1), "single_owner": "", "mode_changed_at": time.Now().UTC()})
	if err != nil && mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

func (s *Store) Leader(ctx context.Context) (Leader, error) {
	var l Leader
	err := s.leases().FindOne(ctx, bson.M{"_id": leaderID}).Decode(&l)
	return l, err
}

// RenewLeader renews the lease held by me at the given term.
func (s *Store) RenewLeader(ctx context.Context, me string, term int64) (bool, error) {
	r, err := s.leases().UpdateOne(ctx, bson.M{"_id": leaderID, "owner": me, "term": term}, bson.M{"$currentDate": renewedNow()})
	if err != nil {
		return false, err
	}
	return r.MatchedCount == 1, nil
}

// TakeLeader takes an expired lease observed at (owner, term); the term
// increments, fencing every write of the previous leader.
func (s *Store) TakeLeader(ctx context.Context, me string, seen Leader, now time.Time) (bool, error) {
	filter := bson.M{"_id": leaderID, "owner": seen.Owner, "term": seen.Term, "renewed_at": bson.M{"$lt": now.Add(-Lease)}}
	r, err := s.leases().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"owner": me}, "$inc": bson.M{"term": int64(1)}, "$currentDate": renewedNow()})
	if err != nil {
		return false, err
	}
	return r.ModifiedCount == 1, nil
}

// ResignLeader expires the lease if this member holds it.
func (s *Store) ResignLeader(ctx context.Context, me string) error {
	_, err := s.leases().UpdateOne(ctx, bson.M{"_id": leaderID, "owner": me}, bson.M{"$set": bson.M{"renewed_at": time.Unix(0, 0).UTC()}})
	return err
}

// SetMode changes the effective mode. The term fences a paused former leader:
// any takeover since its read increments the term. singleOwner is written in
// the same update.
func (s *Store) SetMode(ctx context.Context, me string, term, epoch int64, mode, singleOwner string) (bool, error) {
	filter := bson.M{"_id": leaderID, "owner": me, "term": term, "mode_epoch": epoch}
	r, err := s.leases().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"mode": mode, "mode_epoch": epoch + 1, "single_owner": singleOwner}, "$currentDate": bson.M{"mode_changed_at": true}})
	if err != nil {
		return false, err
	}
	return r.ModifiedCount == 1, nil
}

// SetSingleOwner replaces the single-mode owner if it is still `old` and the
// mode has not changed meanwhile. Any instance may run it.
func (s *Store) SetSingleOwner(ctx context.Context, epoch int64, old, next string) (bool, error) {
	r, err := s.leases().UpdateOne(ctx, bson.M{"_id": leaderID, "mode": ModeSingle, "mode_epoch": epoch, "single_owner": old}, bson.M{"$set": bson.M{"single_owner": next}})
	if err != nil {
		return false, err
	}
	return r.ModifiedCount == 1, nil
}

func (s *Store) Buckets(ctx context.Context) ([]Bucket, error) {
	c, err := s.buckets().Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var out []Bucket
	err = c.All(ctx, &out)
	return out, err
}

// RenewBuckets renews every bucket owned by me and returns how many matched.
func (s *Store) RenewBuckets(ctx context.Context, me string) (int64, error) {
	r, err := s.buckets().UpdateMany(ctx, bson.M{"owner": me}, bson.M{"$currentDate": renewedNow()})
	if err != nil {
		return 0, err
	}
	return r.MatchedCount, nil
}

// ClaimBucket takes a bucket observed at `seen` that is unowned, released, or
// expired at database time now, and still at the observed owner epoch.
func (s *Store) ClaimBucket(ctx context.Context, seen Bucket, me string, now time.Time) (Bucket, bool, error) {
	filter := bson.M{"_id": seen.ID, "owner_epoch": seen.OwnerEpoch, "$or": bson.A{bson.M{"owner": ""}, bson.M{"released": true}, bson.M{"renewed_at": bson.M{"$lt": now.Add(-Lease)}}}}
	update := bson.M{"$set": bson.M{"owner": me, "released": false, "target": "", "previous_owner": seen.Owner}, "$inc": bson.M{"owner_epoch": int64(1), "seq": int64(1)}, "$currentDate": renewedNow()}
	var out Bucket
	err := s.buckets().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&out)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Bucket{}, false, nil
	}
	if err != nil {
		return Bucket{}, false, err
	}
	return out, true, nil
}

// ReleaseBucket records a confirmed release: all write work of the bucket has
// ended on this instance.
func (s *Store) ReleaseBucket(ctx context.Context, id, me string, epoch int64) (bool, error) {
	r, err := s.buckets().UpdateOne(ctx, bson.M{"_id": id, "owner": me, "owner_epoch": epoch}, bson.M{"$set": bson.M{"owner": "", "released": true}, "$inc": bson.M{"seq": int64(1)}})
	if err != nil {
		return false, err
	}
	return r.ModifiedCount == 1, nil
}

// SetTarget asks the owner of a bucket to hand it over (planned move). Only
// a valid leader writes targets; the target term must not go backwards.
func (s *Store) SetTarget(ctx context.Context, id, target string, term int64) (bool, error) {
	r, err := s.buckets().UpdateOne(ctx, bson.M{"_id": id, "target_term": bson.M{"$lte": term}}, bson.M{"$set": bson.M{"target": target, "target_term": term}})
	if err != nil {
		return false, err
	}
	return r.ModifiedCount == 1, nil
}

// MarkRebalanced records the last rebalance (leader only).
func (s *Store) MarkRebalanced(ctx context.Context, me string, term int64) error {
	_, err := s.leases().UpdateOne(ctx, bson.M{"_id": leaderID, "owner": me, "term": term}, bson.M{"$currentDate": bson.M{"rebalanced_at": true}})
	return err
}

// HeavyGitSlots caps first clones and full repacks across the cluster: each
// one parses large packs in memory (8 GB+ for the largest repositories).
var HeavyGitSlots = 4

func heavySlotID(i int) string { return fmt.Sprintf("heavy-git-%d", i) }

// EnsureHeavySlots creates the slot documents once.
func (s *Store) EnsureHeavySlots(ctx context.Context) error {
	for i := 0; i < HeavyGitSlots; i++ {
		_, err := s.leases().InsertOne(ctx, bson.M{"_id": heavySlotID(i), "owner": "", "renewed_at": time.Unix(0, 0).UTC()})
		if err != nil && !mongo.IsDuplicateKeyError(err) {
			return err
		}
	}
	return nil
}

// AcquireHeavySlot takes a free or expired slot (database time now) for me.
func (s *Store) AcquireHeavySlot(ctx context.Context, me string, now time.Time) (string, bool, error) {
	for i := 0; i < HeavyGitSlots; i++ {
		id := heavySlotID(i)
		r, err := s.leases().UpdateOne(ctx, bson.M{"_id": id, "$or": bson.A{bson.M{"owner": ""}, bson.M{"renewed_at": bson.M{"$lt": now.Add(-Lease)}}}}, bson.M{"$set": bson.M{"owner": me}, "$currentDate": renewedNow()})
		if err != nil {
			return "", false, err
		}
		if r.ModifiedCount == 1 {
			return id, true, nil
		}
	}
	return "", false, nil
}

// RenewHeavySlots keeps my slots alive (with the member heartbeat).
func (s *Store) RenewHeavySlots(ctx context.Context, me string) error {
	_, err := s.leases().UpdateMany(ctx, bson.M{"_id": bson.M{"$regex": "^heavy-git-"}, "owner": me}, bson.M{"$currentDate": renewedNow()})
	return err
}

func (s *Store) ReleaseHeavySlot(ctx context.Context, id, me string) error {
	_, err := s.leases().UpdateOne(ctx, bson.M{"_id": id, "owner": me}, bson.M{"$set": bson.M{"owner": ""}})
	return err
}
