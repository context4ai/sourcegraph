package sso

import (
	"context"
	"regexp"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const apiKeyCollection = "sourcegraph_api_keys"

func (s *MongoStore) ensureAPIKeyIndexes(ctx context.Context) error {
	_, err := s.DB.Collection(apiKeyCollection).Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("api_key_owner")},
		{Keys: bson.D{{Key: "key_hash", Value: 1}}, Options: options.Index().SetName("api_key_digest").SetUnique(true)},
		// Only temporary keys have max_expires_at: they are removed after it;
		// other keys stay, expired ones included.
		{Keys: bson.D{{Key: "max_expires_at", Value: 1}}, Options: options.Index().SetName("api_key_temporary_expiry").SetExpireAfterSeconds(0)},
	})
	return authStoreError(err)
}
func (s *MongoStore) CreateAPIKey(ctx context.Context, key APIKey) error {
	_, err := s.DB.Collection(apiKeyCollection).InsertOne(ctx, key)
	return authStoreError(err)
}
func (s *MongoStore) ListAPIKeys(ctx context.Context, owner, after string, limit int) ([]APIKey, error) {
	filter := bson.M{"user_id": owner}
	if after != "" {
		filter["_id"] = bson.M{"$gt": after}
	}
	cursor, err := s.DB.Collection(apiKeyCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, authStoreError(err)
	}
	defer cursor.Close(ctx)
	var records []APIKey
	err = cursor.All(ctx, &records)
	return records, authStoreError(err)
}
func (s *MongoStore) DeleteAPIKey(ctx context.Context, owner, id string) (bool, error) {
	result, err := s.DB.Collection(apiKeyCollection).DeleteOne(ctx, bson.M{"_id": id, "user_id": owner})
	if err != nil {
		return false, authStoreError(err)
	}
	if result.DeletedCount == 0 {
		return false, nil
	}
	_, err = s.deleteChildKeys(ctx, owner, id)
	return true, err
}

// deleteChildKeys deletes the temporary keys created from the owner's key id
// and returns how many.
func (s *MongoStore) deleteChildKeys(ctx context.Context, owner, id string) (int, error) {
	result, err := s.DB.Collection(apiKeyCollection).DeleteMany(ctx, bson.M{"user_id": owner, "parent_id": id})
	if err != nil {
		return 0, authStoreError(err)
	}
	return int(result.DeletedCount), nil
}

func (s *MongoStore) FindAPIKey(ctx context.Context, hash string) (APIKey, error) {
	var key APIKey
	err := s.DB.Collection(apiKeyCollection).FindOne(ctx, bson.M{"key_hash": hash}).Decode(&key)
	return key, authStoreError(err)
}

func (s *MongoStore) UpdateAPIKeyScope(ctx context.Context, owner, id string, tags []string, excludePublic bool) (bool, error) {
	set := bson.M{"exclude_public": excludePublic}
	update := bson.M{"$set": set}
	if len(tags) > 0 {
		set["scope_tags"] = tags
	} else {
		update["$unset"] = bson.M{"scope_tags": ""}
	}
	result, err := s.DB.Collection(apiKeyCollection).UpdateOne(ctx, bson.M{"_id": id, "user_id": owner, "temporary": bson.M{"$ne": true}}, update)
	if err != nil {
		return false, authStoreError(err)
	}
	if result.MatchedCount == 0 {
		return false, nil
	}
	_, err = s.deleteChildKeys(ctx, owner, id)
	return true, err
}

// RenameScopeTag reads the few keys holding the tag and rewrites each scope.
func (s *MongoStore) RenameScopeTag(ctx context.Context, from, to string, dropFrom bool) (int, error) {
	pattern := "^" + regexp.QuoteMeta(from) + "$"
	cursor, err := s.DB.Collection(apiKeyCollection).Find(ctx, bson.M{"scope_tags": bson.M{"$regex": pattern, "$options": "i"}})
	if err != nil {
		return 0, authStoreError(err)
	}
	var keys []APIKey
	if err = cursor.All(ctx, &keys); err != nil {
		return 0, authStoreError(err)
	}
	// Counted by documents actually changed, so a temporary key already
	// deleted with its parent is not counted twice.
	changed := 0
	for _, k := range keys {
		if k.Temporary {
			result, err := s.DB.Collection(apiKeyCollection).DeleteOne(ctx, bson.M{"_id": k.ID})
			if err != nil {
				return changed, authStoreError(err)
			}
			changed += int(result.DeletedCount)
			continue
		}
		tags := RenameScope(k.Tags, from, to, dropFrom)
		update := bson.M{"$set": bson.M{"scope_tags": tags}}
		if len(tags) == 0 {
			update = bson.M{"$unset": bson.M{"scope_tags": ""}} // as UpdateAPIKeyScope: no tags = all tags
		}
		result, err := s.DB.Collection(apiKeyCollection).UpdateOne(ctx, bson.M{"_id": k.ID}, update)
		if err != nil {
			return changed, authStoreError(err)
		}
		if result.ModifiedCount == 0 {
			continue // scope unchanged: its temporary keys stay valid
		}
		changed += int(result.ModifiedCount)
		n, err := s.deleteChildKeys(ctx, k.UserID, k.ID)
		changed += n
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func (s *MongoStore) GetAPIKey(ctx context.Context, owner, id string) (APIKey, error) {
	var key APIKey
	err := s.DB.Collection(apiKeyCollection).FindOne(ctx, bson.M{"_id": id, "user_id": owner}).Decode(&key)
	return key, authStoreError(err)
}

func (s *MongoStore) CountTemporaryAPIKeys(ctx context.Context, owner string, now time.Time) (int, error) {
	n, err := s.DB.Collection(apiKeyCollection).CountDocuments(ctx, bson.M{"user_id": owner, "temporary": true, "expires_at": bson.M{"$gt": now}})
	return int(n), authStoreError(err)
}

func (s *MongoStore) ExtendAPIKey(ctx context.Context, id string, expires time.Time) error {
	_, err := s.DB.Collection(apiKeyCollection).UpdateOne(ctx, bson.M{"_id": id, "temporary": true, "expires_at": bson.M{"$lt": expires}}, bson.M{"$set": bson.M{"expires_at": expires}})
	return authStoreError(err)
}

// Codes share the login flows' collection and its expiry index.
func (s *MongoStore) PutCLICode(ctx context.Context, c CLICode) error {
	_, err := s.DB.Collection("sourcegraph_login_flows").InsertOne(ctx, c)
	return authStoreError(err)
}

func (s *MongoStore) TakeCLICode(ctx context.Context, id string, now time.Time) (CLICode, error) {
	var c CLICode
	err := s.DB.Collection("sourcegraph_login_flows").FindOneAndDelete(ctx, bson.M{"_id": id, "kind": "cli-code", "expires_at": bson.M{"$gt": now}}).Decode(&c)
	return c, authStoreError(err)
}
