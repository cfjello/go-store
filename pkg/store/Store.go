package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"sync"

	"github.com/cfjello/go-store/internal/database"
	"github.com/cfjello/go-store/pkg/dynReflect"

	// "github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/config"
	"github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/perf"
	"github.com/cfjello/go-store/pkg/types"
	"github.com/cfjello/go-store/pkg/util"
)

/*
type StoreIntf[T any] interface {
	Register(args types.RegisterArgs) (types.MetaData, error)
	IsRegistered(key string) bool
	Set(args types.SetArgs) (types.MetaData, error)
	Has(key string) bool
	// HasStoreID(storeID string) bool
	UnRegister(key string) bool
	SetMetaData(key string, meta types.MetaData) bool
	GetMetaData(key string) (types.MetaData, error)
	Get(storeID string, key string) (interface{}, error)
	// GetTypedCall(key string, storeID string) (any, error)
	// GetStoreIDs(objType string, jobID string) []string
	// GetStoreID(key string) (string, error)
	// SetJobIdx(adt types.ADT_Job) bool
}
*/

// Store implements a key-value store
type Store struct {
	InitStoreId string
	SoftDel     string
	DB          *database.DBService
	// job         *job.JobService

	objectCache // caches references to existing registered objects, keyed by store key

	updMethod string

	// notifier receives change notifications after successful Set/Publish
	// calls. Set once during setup via SetNotifier (nil-safe: no notifier
	// means no notifications).
	notifier   Notifier
	jobOnce    sync.Once
	jobService *job.JobService
}

// var Store *StoreService

// NewStore creates a new store
func New(dbServ *database.DBService, reset bool) *Store {

	if dbServ == nil {
		dbServ = database.New(reset)
		// defer dbServ.Close() // Ensure the database is closed when the program exits
	}
	if dbServ == nil {
		panic("failed to initialize database service")
	}
	return &Store{
		InitStoreId: "0000",
		SoftDel:     "0000",
		DB:          dbServ,
		updMethod:   config.DefaultConfig().Names.UpdMethod,
		objectCache: objectCache{cache: make(map[string]any)},
		// job:         job.NewJobService(),
	}
}

var (
	storeInstance *Store
	storeOnce     sync.Once
)

// NewStoreService returns the process-wide singleton Store, creating it on the
// first call. reset is only honored on that first call; later calls return the
// existing instance regardless of reset, mirroring database.New's reuse behavior.
func NewStoreService(reset bool) *Store {
	storeOnce.Do(func() {
		storeInstance = New(nil, reset)
	})
	return storeInstance
}

// UpdMethod returns the name of the no-argument method invoked on a cached
// object when a run-graph node is dirty.
func (s *Store) UpdMethod() string {
	return s.updMethod
}

// DBService returns the database used by the store.
func (s *Store) DBService() *database.DBService { return s.DB }

// JobService returns this store's lazily constructed job service.
func (s *Store) JobService() *job.JobService {
	s.jobOnce.Do(func() { s.jobService = job.NewLocalJobService(s) })
	return s.jobService
}

// Register registers an object in the store
func (s *Store) Register(args types.RegisterArgs) (types.MetaData, error) {
	return s.register(args, false)
}

// RegisterRaw registers a complete JSON-serializable payload without Go methods.
// Raw objects are fixed and their decoding type is chosen by the reader.
func (s *Store) RegisterRaw(args types.RegisterArgs) (types.MetaData, error) {
	return s.register(args, true)
}

func (s *Store) register(args types.RegisterArgs, raw bool) (types.MetaData, error) {
	defer perf.Track("store.Register")()

	if args.Key == "" {
		return types.MetaData{}, errors.New("the key cannot be empty")
	}

	if args.Object == nil && !raw {
		return types.MetaData{}, fmt.Errorf("the address of the object is not valid")
	}
	payload := args.Object
	payloadType := reflect.TypeOf(payload)
	if !raw {
		var err error
		payload, payloadType, err = payloadOf(args.Object)
		if err != nil {
			return types.MetaData{}, fmt.Errorf("register %q: %w", args.Key, err)
		}
	}
	previous, err := s.GetMeta(args.Key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return types.MetaData{}, fmt.Errorf("register %q: read existing metadata: %w", args.Key, err)
	}
	if err == nil && ((previous.Raw && !raw) ||
		(previous.TypeID != "" && (raw || previous.TypeID != payloadTypeID(payloadType)))) {
		return types.MetaData{}, fmt.Errorf("register %q: payload type differs from existing registration", args.Key)
	}
	// A nil limit keeps whatever policy the key already has.
	var maxVersions *int
	if args.Retention != nil {
		if args.Retention.MaxVersions < 0 {
			return types.MetaData{}, errors.New("retention max versions cannot be negative")
		}
		if args.Retention.MaxVersions > 0 {
			maxVersions = &args.Retention.MaxVersions
		}
	}
	release, err := s.DB.HoldVersions(args.Key)
	if err != nil {
		return types.MetaData{}, err
	}
	defer release()
	if raw {
		args.Fixed = true
	} else if method := reflect.ValueOf(args.Object).MethodByName(s.updMethod); method.IsValid() {
		if method.Type().NumIn() != 0 || method.Type().NumOut() != 1 || method.Type().Out(0) != errorType {
			return types.MetaData{}, fmt.Errorf("object %q must implement %s() error", args.Key, s.updMethod)
		}
	} else {
		args.Fixed = true
	}
	// Cache a reference to the registered object for later retrieval by key
	s.SetCache(args.Key, args.Object)

	reg := "reg"
	if args.Init {
		reg = "reg&set"
	}
	parentKey := args.Key
	if args.ParentKey != "" {
		parentKey = args.ParentKey
	}

	meta := types.MetaData{
		Key:       args.Key,
		Oper:      reg,
		Init:      args.Init,
		Fixed:     args.Fixed,
		ParentKey: parentKey,
		Check:     args.Check,
		SoftDel:   s.SoftDel,
		AlwaysRun: args.AlwaysRun,
		Raw:       raw,
	}

	// Resolve the dependencies for the metadata: when the parent key equals the
	// key, use the dependencies from the register arguments; when it differs,
	// merge the parent's dependencies with the ones provided. Default to an
	// empty list when there are no dependencies. The notify list resolves the
	// same way: a parent's notify list propagates to objects registered under it.
	var dependsOn types.Dependencies
	var notifyTo types.NotifyList
	if parentKey == args.Key {
		dependsOn.SetDeps(args.DependsOn.DependsOn)
		notifyTo.Set(args.NotifyTo)
	} else {
		parentMeta, err := s.GetMeta(parentKey)
		if err != nil {
			return types.MetaData{}, fmt.Errorf("failed to get metadata for parent key %q: %v", parentKey, err)
		}
		dependsOn.SetDeps(parentMeta.DependsOn.GetDeps())
		dependsOn.MergeDeps(args.DependsOn)
		notifyTo.Set(parentMeta.NotifyTo)
		notifyTo.Merge(args.NotifyTo)
	}
	if len(dependsOn.DependsOn) == 0 {
		dependsOn.DependsOn = []string{}
	}
	meta.DependsOn = dependsOn
	meta.NotifyTo = notifyTo

	// Record the declared payload type, including nil interface and pointer values.
	meta.TypeInfo = dynReflect.BuildTypeInfoFromType(payloadType)
	if !raw {
		meta.TypeID = payloadTypeID(payloadType)
	}
	// Register the key in the store
	if !s.SetMeta(meta.Key, meta) {
		return types.MetaData{}, fmt.Errorf("failed to register object named: %s", args.Key)
	}
	meta.Retention, err = s.DB.ApplyRetention(meta.Key, maxVersions)
	if err != nil {
		return types.MetaData{}, err
	}
	if meta.Init {
		checkMode := types.CheckSkip
		if args.Check {
			checkMode = types.CheckOn
		}
		res := s.DB.SetData(args.Key, types.SetArgs{
			Key:       args.Key,
			Object:    payload,
			JobId:     "",
			Check:     checkMode,
			ParentKey: meta.ParentKey,
		})
		if !res {
			meta.Init = false
			return meta, fmt.Errorf("failed to store object for key %s", args.Key)
		}

		return meta, nil
	}
	return meta, nil
}

// Threshold limits the number of stored versions of a registered key. Older
// versions are removed in the background once no job, iterator or pin needs
// them. Zero removes the limit.
func (s *Store) Threshold(key string, maxVersions int) error {
	if key == "" {
		return errors.New("the key cannot be empty")
	}
	if maxVersions < 0 {
		return errors.New("retention max versions cannot be negative")
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("object %q is not registered: %w", key, err)
	}
	if meta.Key != key {
		return fmt.Errorf("object %q is not registered", key)
	}
	_, err = s.DB.ApplyRetention(key, &maxVersions)
	return err
}

// Bind attaches a typed object without changing the existing policy. It also
// adds the payload type ID to compatible metadata created by older versions.
func (s *Store) Bind(key string, obj any) error {
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("bind %q: %w", key, err)
	}
	if meta.Raw {
		return fmt.Errorf("bind %q: raw payloads do not have a Go object", key)
	}
	_, _, t, err := payloadMethods(obj)
	if err != nil {
		return fmt.Errorf("bind %q: %w", key, err)
	}
	if (meta.TypeID != "" && meta.TypeID != payloadTypeID(t)) || !meta.TypeInfo.Equal(dynReflect.BuildTypeInfoFromType(t)) {
		return fmt.Errorf("bind %q: payload type %s does not match registered %s", key, t, meta.TypeInfo.Type)
	}
	if !meta.Fixed {
		method := reflect.ValueOf(obj).MethodByName(s.updMethod)
		if !method.IsValid() || method.Type().NumIn() != 0 || method.Type().NumOut() != 1 || method.Type().Out(0) != errorType {
			return fmt.Errorf("bind %q: object must implement %s() error", key, s.updMethod)
		}
	}
	if meta.TypeID == "" {
		meta.TypeID = payloadTypeID(t)
		if !s.SetMeta(key, meta) {
			return fmt.Errorf("bind %q: failed to update legacy type metadata", key)
		}
	}
	s.SetCache(key, obj)
	return nil
}

// BindRaw migrates legacy raw metadata or supplies an optional local sample
// for raw iteration. Migration makes the object fixed and preserves versions.
func (s *Store) BindRaw(key string, sample any) error {
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("bind raw %q: %w", key, err)
	}
	if meta.TypeID != "" {
		return fmt.Errorf("bind raw %q: object has a typed payload", key)
	}
	if !meta.Raw {
		meta.Raw = true
		meta.Fixed = true
		if !s.SetMeta(key, meta) {
			return fmt.Errorf("bind raw %q: failed to update legacy metadata", key)
		}
	}
	s.SetCache(key, sample)
	return nil
}

// IsRegistered checks if a key is registered
func (s *Store) IsRegistered(key string) bool {
	_, err := s.GetMeta(key, key)
	return err == nil
}

// Set stores an object in the store
func (s *Store) Set(args types.SetArgs) (types.MetaData, error) {
	defer perf.Track("store.Set")()

	if args.Key == "" {
		return types.MetaData{}, errors.New("an named object must be passed to the store")
	}
	release, err := s.DB.HoldVersions(args.Key)
	if err != nil {
		return types.MetaData{}, err
	}
	defer release()

	// Set always allocates its store ID inside the database transaction.
	args.StoreId = ""

	if args.ParentKey == "" {
		args.ParentKey = args.Key
	}

	meta, err := s.GetMeta(args.Key, args.ParentKey)
	if err != nil {
		return types.MetaData{}, fmt.Errorf("object %s is not registered: %v", args.Key, err)
	}
	if meta.Key != args.Key {
		return types.MetaData{}, fmt.Errorf("object %s is not registered", args.Key)
	}

	if args.Fixed != nil && *args.Fixed != meta.Fixed {
		if meta.Init {
			return types.MetaData{}, fmt.Errorf("cannot change Fixed on initialized object %s", meta.Key)
		}
		if !*args.Fixed {
			obj, ok := s.GetCache(meta.Key)
			if meta.Raw || !ok || obj == nil {
				return types.MetaData{}, fmt.Errorf("cannot make %q runnable without an update method", meta.Key)
			}
			method := reflect.ValueOf(obj).MethodByName(s.updMethod)
			if !method.IsValid() || method.Type().NumIn() != 0 || method.Type().NumOut() != 1 || method.Type().Out(0) != errorType {
				return types.MetaData{}, fmt.Errorf("cannot make %q runnable without %s() error", meta.Key, s.updMethod)
			}
		}
	}

	// args.Check left unspecified (CheckNone) defers to the existing metadata's Check flag
	check := args.Check.Resolve(meta.Check)
	payload := args.Object
	if !meta.Raw {
		payloadType, err := s.registeredPayloadType(meta.Key)
		if err != nil {
			return types.MetaData{}, err
		}
		payload, err = valueForPayload(args.Object, payloadType)
		if err != nil {
			return types.MetaData{}, fmt.Errorf("set %q: %w", args.Key, err)
		}
	}
	if check {
		if err := s.ValidateCached(meta.Key); err != nil {
			return types.MetaData{}, err
		}
	}
	changed := false
	if args.Fixed != nil && *args.Fixed != meta.Fixed {
		meta.Fixed = *args.Fixed
		changed = true
	}
	if args.AlwaysRun != nil && *args.AlwaysRun != meta.AlwaysRun {
		meta.AlwaysRun = *args.AlwaysRun
		changed = true
	}
	if changed && !s.SetMeta(meta.Key, meta) {
		return types.MetaData{}, fmt.Errorf("failed to update metadata for %q", meta.Key)
	}
	// Store the complete payload exactly once.
	args.Object = payload
	if !s.DB.SetData(args.Key, args) {
		return types.MetaData{}, fmt.Errorf("failed to store data for %s", meta.Key)
	}
	s.scheduleRetention(args.Key)
	// The write succeeded: notify every object named in the notify list.
	s.notifyChange(meta)
	return meta, nil
}

func (s *Store) Publish(args types.SetArgs) bool {
	defer perf.Track("store.Publish")()
	release, err := s.DB.HoldVersions(args.Key)
	if err != nil {
		log.Printf("failed to protect published key %q: %v", args.Key, err)
		return false
	}
	defer release()
	args.Publish = true
	meta, err := s.GetMeta(args.Key)
	if err != nil {
		log.Printf("failed to publish unregistered key %q: %v", args.Key, err)
		return false
	}
	if !meta.Raw {
		payloadType, err := s.registeredPayloadType(meta.Key)
		if err != nil {
			log.Printf("failed to publish %q: %v", args.Key, err)
			return false
		}
		args.Object, err = valueForPayload(args.Object, payloadType)
		if err != nil {
			log.Printf("failed to publish %q: %v", args.Key, err)
			return false
		}
	}
	if !s.DB.SetData(args.Key, args) {
		return false
	}
	s.scheduleRetention(args.Key)
	// The write succeeded: notify every object named in the notify list. A
	// metadata lookup failure only skips the notification, never the publish.
	s.notifyChange(meta)
	return true
}

// IsPublished checks if a key has been published
func (s *Store) IsPublished(key string) bool {
	meta, err := s.GetMeta(key, key)
	if err != nil {
		return false
	}
	return meta.Init
}

// Has is an alias for IsRegistered
func (s *Store) Has(key string) bool {
	return s.IsRegistered(key)
}

// UnRegister removes a key from the store
func (s *Store) UnRegister(key string) bool {
	meta, err := s.GetMeta(key, key)
	if err != nil {
		return false
	}
	meta.SoftDel = util.Ulid()
	return s.SetMeta(key, meta)
}

// SetMeta sets metadata for a key
func (s *Store) SetMeta(key string, meta types.MetaData) bool {
	defer perf.Track("store.SetMeta")()
	return s.DB.SetMeta(key, meta)
}

// GetMeta gets metadata for a key
func (s *Store) GetMeta(key string, schemaKeys ...string) (types.MetaData, error) {
	defer perf.Track("store.GetMeta")()
	schemaKey := key
	if len(schemaKeys) > 0 {
		schemaKey = schemaKeys[0]
	}
	meta, err := s.DB.GetMeta(key, schemaKey)
	if err != nil {
		return types.MetaData{}, err
	}
	return meta, nil
}

// GetCurrStoreID returns the current (newest) store ID registered for a key.
func (s *Store) GetCurrStoreID(key string) (string, error) {
	return s.DB.GetCurrStoreID(key)
}

// withMetaDeps validates the dependency keys, fetches the metadata for key, applies
// mutate to its Dependencies, and persists the result. The isValid callback used for
// dependency registration checks is s.IsRegistered.
func (s *Store) withMetaDeps(key string, deps []string, mutate func(*types.Dependencies)) error {
	if key == "" {
		return errors.New("the key cannot be empty")
	}
	if err := types.ValidateDeps(key, s.IsRegistered, deps...); err != nil {
		return err
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("cannot get metadata for %q: %v", key, err)
	}
	mutate(&meta.DependsOn)
	if !s.SetMeta(key, meta) {
		return fmt.Errorf("failed to update dependencies for %q", key)
	}
	return nil
}

// SetDeps replaces the dependency list of the object identified by key with keys
func (s *Store) SetDeps(key string, keys []string) error {
	return s.withMetaDeps(key, keys, func(d *types.Dependencies) {
		d.SetDeps(keys)
	})
}

// GetDeps returns the dependency list of the object identified by key
func (s *Store) GetDeps(key string) ([]string, error) {
	if key == "" {
		return nil, errors.New("the key cannot be empty")
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return nil, fmt.Errorf("cannot get metadata for %q: %v", key, err)
	}
	return meta.DependsOn.GetDeps(), nil
}

// AddDeps appends keys to the dependency list of the object identified by key
func (s *Store) AddDeps(key string, keys ...string) error {
	return s.withMetaDeps(key, keys, func(d *types.Dependencies) {
		d.AddDeps(keys...)
	})
}

// RemoveDeps removes keys from the dependency list of the object identified by key
func (s *Store) RemoveDeps(key string, keys ...string) error {
	if key == "" {
		return errors.New("the key cannot be empty")
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("cannot get metadata for %q: %v", key, err)
	}
	meta.DependsOn.RemoveDeps(keys...)
	if !s.SetMeta(key, meta) {
		return fmt.Errorf("failed to update dependencies for %q", key)
	}
	return nil
}

// MergeDeps unions the dependency lists of srcKeys into the object identified by key
func (s *Store) MergeDeps(key string, srcKeys []string) error {
	if key == "" {
		return errors.New("the key cannot be empty")
	}
	if err := types.ValidateDeps(key, s.IsRegistered, srcKeys...); err != nil {
		return err
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return fmt.Errorf("cannot get metadata for %q: %v", key, err)
	}
	for _, src := range srcKeys {
		srcMeta, err := s.GetMeta(src)
		if err != nil {
			return fmt.Errorf("cannot get metadata for dependency %q: %v", src, err)
		}
		meta.DependsOn.MergeDeps(srcMeta.DependsOn)
	}
	if !s.SetMeta(key, meta) {
		return fmt.Errorf("failed to update dependencies for %q", key)
	}
	return nil
}

// Get gets an object from the store
func (s *Store) Get(storeID string, key string, userObj any) (any, error) {
	defer perf.Track("store.Get")()
	if key == "" && storeID == "" {
		return *new(any), errors.New("no \"key\" provided for Get()")
	}
	var release func()
	var err error
	if storeID != "" {
		key, release, err = s.DB.PinVersion(key, storeID)
	} else {
		release, err = s.DB.ReadGuard(key, "")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to protect version %q: %w", storeID, err)
	}
	defer release()
	// Here we lookup the latest storeID from metadata if not provided
	if storeID == "" {
		SID, err := s.DB.GetCurrStoreID(key)
		if err != nil {
			return *new(any), errors.New("no \"default storeId\" provided for Get()")
		}
		storeID = SID
	}
	if storeID == "" || storeID == "0000" {
		return *new(any), errors.New("no \"storeId\" provided for getData()")
	}

	meta, err := s.GetMeta(key)
	if err != nil {
		return nil, fmt.Errorf("get metadata for %q: %w", key, err)
	}
	dest := userObj
	var setter reflect.Value
	var expected reflect.Type
	if !meta.Raw {
		expected, err = s.registeredPayloadType(key)
		if err != nil {
			return nil, err
		}
	}
	directTarget := !meta.Raw && userObj != nil && reflect.TypeOf(userObj) == reflect.PointerTo(expected)
	if !meta.Raw && !directTarget && userObj != nil && reflect.ValueOf(userObj).MethodByName("Get").IsValid() {
		_, set, t, err := payloadMethods(userObj)
		if err != nil {
			return nil, err
		}
		if !meta.Raw {
			if t != expected {
				return nil, fmt.Errorf("get %q: payload type %s, want %s", key, t, expected)
			}
		}
		dest = reflect.New(t).Interface()
		setter = set
	} else if !meta.Raw {
		if userObj == nil {
			dest = reflect.New(expected).Interface()
		} else if _, rawJSON := userObj.(*json.RawMessage); !rawJSON && reflect.TypeOf(userObj) != reflect.PointerTo(expected) {
			return nil, fmt.Errorf("get %q: destination has type %T, want *%s", key, userObj, expected)
		}
	}
	objData, err := s.DB.GetData(storeID, dest)
	if err != nil {
		return *new(any), fmt.Errorf("failed to fetch data for %s with storeId: %s: %v", key, storeID, err)
	}
	if setter.IsValid() {
		result := setter.Call([]reflect.Value{reflect.ValueOf(dest).Elem()})
		if !result[0].IsNil() {
			return nil, fmt.Errorf("set payload for %q: %w", key, result[0].Interface().(error))
		}
		return userObj, nil
	}
	if !meta.Raw && userObj == nil {
		return reflect.ValueOf(dest).Elem().Interface(), nil
	}
	return objData, nil
}

func (s *Store) scheduleRetention(key string) {
	if err := s.DB.RefreshRetention(key); err != nil {
		log.Printf("failed to schedule retention for %q: %v", key, err)
	}
}

// PinVersion protects an existing version from cleanup until the returned
// release function is called. The release function is safe to call twice.
func (s *Store) PinVersion(key, storeID string) (func(), error) {
	_, release, err := s.DB.PinVersion(key, storeID)
	return release, err
}

/*

// GetData gets data for a key
func (s *Store) GetTypedCall(key string, storeID string) (any, error) {
	result := s.GetTyped(s, storeID, key)
	if err != nil {
		return nil, err
	}
	return result.Data, nil
}
*/

/*

// GetStoreIDs gets store IDs for a type
func (s *Store) GetStoreIDs(objType string, jobID string) []string {
	if jobID == "" {
		jobID = "%"
	}
	return s.db.GetStoreIDsByType(objType, jobID)
}


// GetStoreID gets the store ID for a key
func (s *Store) GetStoreID(key string) (string, error) {
	meta, err := s.GetMetaData(key)
	if err != nil {
		return "", err
	}
	return meta.StoreID, nil
}

// SetJobIdx sets a job index
func (s *Store) SetJobIdx(adt ADT_Job) bool {
	adtJSON, err := json.Marshal(adt)
	if err != nil {
		return false
	}
	res := s.db.InsertJob(adt.JobID, adt.StoreID, string(adtJSON))
	return res == 1
}


func YourFunction(firstParam SomeType, schemaKeys ...string) {
	var schemaKey string
	if len(schemaKeys) > 0 {
		schemaKey = schemaKeys[0]
	}
	// Use schemaKey (will be empty string if not provided)
}

// Usage:
YourFunction(firstParam)              // schemaKey will be ""
YourFunction(firstParam, "mySchema")  // schemaKey will be "mySchema"
*/
