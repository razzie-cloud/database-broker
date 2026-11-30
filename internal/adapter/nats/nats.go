package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"
	"github.com/razzie-cloud/database-broker/internal/adapter"
)

const registryBucket = "broker_instances"

type instance struct {
	Account     string    `json:"account"`
	Credentials string    `json:"credentials"`
	CreatedAt   time.Time `json:"created_at"`
	URI         string    `json:"uri"`
}

func (i instance) GetJSON() any   { return i }
func (i instance) GetURI() string { return i.URI }

type reservation struct {
	Instance instance `json:"instance"`
	Claim    string   `json:"claim"`
	Ready    bool     `json:"ready"`
}

type Adapter struct {
	uri      string
	operator nkeys.KeyPair
	system   *nats.Conn
	registry *nats.Conn
	kv       jetstream.KeyValue
}

func New(uri, identityFile string) (*Adapter, error) {
	endpoint, err := url.Parse(uri)
	if err != nil || (endpoint.Scheme != "nats" && endpoint.Scheme != "tls") ||
		endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "" ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || strings.ContainsAny(uri, ",#") {
		return nil, errors.New("NATS_URI must be a nats:// or tls:// server URI without credentials")
	}
	if identityFile == "" {
		return nil, errors.New("NATS_IDENTITY_FILE is required with NATS_URI")
	}
	raw, err := os.ReadFile(identityFile)
	if err != nil {
		return nil, fmt.Errorf("read NATS identity file: %w", err)
	}
	var id identity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, errors.New("invalid NATS identity file")
	}
	prefix, _, err := nkeys.DecodeSeed([]byte(id.OperatorSeed))
	if err != nil || prefix != nkeys.PrefixByteOperator {
		return nil, errors.New("invalid NATS operator seed")
	}
	operator, err := nkeys.FromSeed([]byte(id.OperatorSeed))
	if err != nil {
		return nil, errors.New("invalid NATS operator seed")
	}
	a := &Adapter{uri: uri, operator: operator}
	if err := a.connect(id); err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func (a *Adapter) connect(id identity) error {
	var err error
	a.system, err = dial(a.uri, id.SystemCreds)
	if err != nil {
		return fmt.Errorf("connect to NATS system account: %w", err)
	}
	a.registry, err = dial(a.uri, id.RegistryCreds)
	if err != nil {
		return fmt.Errorf("connect to NATS registry account: %w", err)
	}
	js, err := jetstream.New(a.registry)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.kv, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: registryBucket})
	if err != nil {
		return fmt.Errorf("open NATS broker registry: %w", err)
	}
	return a.Ping(ctx)
}

func dial(uri, credentials string) (*nats.Conn, error) {
	return nats.Connect(uri, nats.UserCredentialBytes([]byte(credentials)),
		nats.Timeout(3*time.Second), nats.MaxReconnects(-1))
}

func (a *Adapter) Close() error {
	if a.system != nil {
		a.system.Close()
	}
	if a.registry != nil {
		a.registry.Close()
	}
	a.operator.Wipe()
	return nil
}

func (a *Adapter) Ping(ctx context.Context) error {
	if _, err := a.system.RequestWithContext(ctx, pingServer, nil); err != nil {
		return err
	}
	_, err := a.kv.Status(ctx)
	return err
}

func (a *Adapter) GetInstances(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	watcher, err := a.kv.WatchAll(ctx, jetstream.IgnoreDeletes())
	if err != nil {
		return nil, err
	}
	defer watcher.Stop()
	names := []string{}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case entry, ok := <-watcher.Updates():
			if !ok {
				return nil, errors.New("NATS registry watch ended before listing completed")
			}
			if entry == nil {
				sort.Strings(names)
				return names, nil
			}
			var r reservation
			if err := json.Unmarshal(entry.Value(), &r); err != nil {
				return nil, errors.New("invalid NATS registry entry")
			}
			if r.Ready {
				names = append(names, entry.Key())
			}
		}
	}
}

func (a *Adapter) GetOrCreateInstance(ctx context.Context, name string) (adapter.Instance, error) {
	if len(name) > 128 {
		return nil, adapter.ErrInstanceNameTooLong
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entry, err := a.kv.Get(ctx, name)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		if err := a.reserve(ctx, name); err != nil {
			return nil, err
		}
		entry, err = a.kv.Get(ctx, name)
	}
	if err != nil {
		return nil, fmt.Errorf("read NATS registry entry: %w", err)
	}
	var r reservation
	if err := json.Unmarshal(entry.Value(), &r); err != nil {
		return nil, errors.New("invalid NATS registry entry")
	}
	if !r.Ready {
		if err := a.publish(ctx, name, r, entry.Revision()); err != nil {
			return nil, err
		}
	}
	r.Instance.URI = a.uri
	return r.Instance, nil
}

func (a *Adapter) reserve(ctx context.Context, name string) error {
	account, claim, err := jetStreamAccount(a.operator, name)
	if err != nil {
		return err
	}
	defer account.Wipe()
	id, err := account.PublicKey()
	if err != nil {
		return err
	}
	credentials, err := userCredentials(account, name, jwt.Permissions{})
	if err != nil {
		return err
	}
	r := reservation{
		Instance: instance{Account: id, Credentials: credentials, CreatedAt: time.Now().UTC()},
		Claim:    claim,
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// KV CAS makes every retry reuse the same account claim and credentials.
	if _, err := a.kv.Create(ctx, name, data); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("reserve NATS account: %w", err)
	}
	return nil
}

func (a *Adapter) publish(ctx context.Context, name string, r reservation, revision uint64) error {
	reply, err := a.system.RequestWithContext(ctx, updateClaims, []byte(r.Claim))
	if err != nil {
		return fmt.Errorf("register NATS account: %w", err)
	}
	var result struct {
		Data struct {
			Account string `json:"account"`
			Code    int    `json:"code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(reply.Data, &result); err != nil ||
		result.Data.Code != 200 || result.Data.Account != r.Instance.Account {
		return errors.New("NATS resolver rejected the account claim")
	}
	r.Ready = true
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := a.kv.Update(ctx, name, data, revision); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("publish NATS account: %w", err)
	}
	return nil
}
