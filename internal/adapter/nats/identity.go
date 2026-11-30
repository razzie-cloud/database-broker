package nats

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

const (
	updateClaims = "$SYS.REQ.CLAIMS.UPDATE"
	pingServer   = "$SYS.REQ.SERVER.PING.IDZ"
)

type identity struct {
	OperatorSeed  string `json:"operator_seed"`
	SystemCreds   string `json:"system_credentials"`
	RegistryCreds string `json:"registry_credentials"`
}

type identityFiles struct {
	Config string `json:"config"`
	Broker string `json:"broker"`
}

// Init writes a matched server config and broker identity into a new directory.
func Init(dir string) error {
	files, err := generateIdentity()
	if err != nil {
		return err
	}
	return files.install(dir)
}

// Export writes the matched files for deployment through a Docker context.
func Export(w io.Writer) error {
	files, err := generateIdentity()
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(files)
}

func generateIdentity() (identityFiles, error) {
	var files identityFiles
	operator, err := nkeys.CreateOperator()
	if err != nil {
		return files, err
	}
	defer operator.Wipe()
	operatorID, err := operator.PublicKey()
	if err != nil {
		return files, err
	}
	seed, err := operator.Seed()
	if err != nil {
		return files, err
	}

	system, err := nkeys.CreateAccount()
	if err != nil {
		return files, err
	}
	defer system.Wipe()
	systemID, err := system.PublicKey()
	if err != nil {
		return files, err
	}
	sysClaim := jwt.NewAccountClaims(systemID)
	sysClaim.Name = "SYS"
	sysJWT, err := sysClaim.Encode(operator)
	if err != nil {
		return files, err
	}
	sysCreds, err := userCredentials(system, "broker", jwt.Permissions{
		Pub: jwt.Permission{Allow: jwt.StringList{updateClaims, pingServer}},
		Sub: jwt.Permission{Allow: jwt.StringList{"_INBOX.>"}},
	})
	if err != nil {
		return files, err
	}

	registry, registryJWT, err := jetStreamAccount(operator, "broker")
	if err != nil {
		return files, err
	}
	defer registry.Wipe()
	registryID, err := registry.PublicKey()
	if err != nil {
		return files, err
	}
	registryCreds, err := userCredentials(registry, "broker", jwt.Permissions{})
	if err != nil {
		return files, err
	}
	opClaim := jwt.NewOperatorClaims(operatorID)
	opClaim.Name = "database-broker"
	opClaim.SystemAccount = systemID
	opJWT, err := opClaim.Encode(operator)
	if err != nil {
		return files, err
	}
	config := fmt.Sprintf(`port: 4222
http: "127.0.0.1:8222"
jetstream { store_dir: "/data/jetstream" }
operator: %q
resolver { type: full, dir: "/data/resolver" }
resolver_preload {
  %s: %q
  %s: %q
}
`, opJWT, systemID, sysJWT, registryID, registryJWT)

	credentials, err := json.Marshal(identity{string(seed), sysCreds, registryCreds})
	if err != nil {
		return files, err
	}
	return identityFiles{Config: config, Broker: string(credentials)}, nil
}

func (files identityFiles) install(dir string) error {
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("NATS identity directory already exists or cannot be accessed")
	}
	temp, err := os.MkdirTemp(filepath.Dir(dir), ".nats-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.WriteFile(filepath.Join(temp, "nats.conf"), []byte(files.Config), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(temp, "broker.json"), []byte(files.Broker), 0600); err != nil {
		return err
	}
	return os.Rename(temp, dir)
}

// Prepare initializes Compose volumes or imports the identity from an earlier setup.
func Prepare(dir, dataDir, legacyDir string) error {
	files, err := readIdentity(dir)
	install := errors.Is(err, os.ErrNotExist)
	if install {
		files, err = readIdentity(legacyDir)
		if errors.Is(err, os.ErrNotExist) {
			for _, name := range []string{"nats.conf", "resolver", "jetstream"} {
				if _, err := os.Lstat(filepath.Join(dataDir, name)); !errors.Is(err, os.ErrNotExist) {
					return errors.New("NATS data already exists; restore its original identity")
				}
			}
			files, err = generateIdentity()
		}
	}
	if err != nil {
		return err
	}
	configPath := filepath.Join(dataDir, "nats.conf")
	config, err := os.ReadFile(configPath)
	if err == nil && string(config) != files.Config {
		return errors.New("NATS data uses a different identity")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if install {
		if err := files.install(dir); err != nil {
			return err
		}
	}
	if config != nil {
		return nil
	}
	stage, err := os.CreateTemp(dataDir, ".nats-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, writeErr := stage.WriteString(files.Config)
	if err := errors.Join(writeErr, stage.Close()); err != nil {
		return err
	}
	return os.Rename(stage.Name(), configPath)
}

func readIdentity(dir string) (identityFiles, error) {
	var files identityFiles
	config, configErr := os.ReadFile(filepath.Join(dir, "nats.conf"))
	broker, brokerErr := os.ReadFile(filepath.Join(dir, "broker.json"))
	if errors.Is(configErr, os.ErrNotExist) && errors.Is(brokerErr, os.ErrNotExist) {
		return files, os.ErrNotExist
	}
	if configErr != nil || brokerErr != nil || len(config) == 0 || len(broker) == 0 {
		return files, errors.New("NATS identity is incomplete or unreadable")
	}
	return identityFiles{Config: string(config), Broker: string(broker)}, nil
}

func jetStreamAccount(operator nkeys.KeyPair, name string) (nkeys.KeyPair, string, error) {
	account, err := nkeys.CreateAccount()
	if err != nil {
		return nil, "", err
	}
	id, err := account.PublicKey()
	if err != nil {
		account.Wipe()
		return nil, "", err
	}
	claims := jwt.NewAccountClaims(id)
	claims.Name = name
	claims.Limits.JetStreamLimits = jwt.JetStreamLimits{
		MemoryStorage: jwt.NoLimit,
		DiskStorage:   jwt.NoLimit,
		Streams:       jwt.NoLimit,
		Consumer:      jwt.NoLimit,
	}
	token, err := claims.Encode(operator)
	if err != nil {
		account.Wipe()
		return nil, "", err
	}
	return account, token, nil
}

func userCredentials(account nkeys.KeyPair, name string, permissions jwt.Permissions) (string, error) {
	user, err := nkeys.CreateUser()
	if err != nil {
		return "", err
	}
	defer user.Wipe()
	id, err := user.PublicKey()
	if err != nil {
		return "", err
	}
	claims := jwt.NewUserClaims(id)
	claims.Name = name
	claims.Permissions = permissions
	token, err := claims.Encode(account)
	if err != nil {
		return "", err
	}
	seed, err := user.Seed()
	if err != nil {
		return "", err
	}
	creds, err := jwt.FormatUserConfig(token, seed)
	return string(creds), err
}
