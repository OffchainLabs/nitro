// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/json"
	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/cmd/util"
	"github.com/offchainlabs/nitro/cmd/util/confighelpers"
	"github.com/offchainlabs/nitro/daprovider/anytrust"
	"github.com/offchainlabs/nitro/daprovider/anytrust/tree"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/util/signature"
)

func main() {
	if strings.Contains(filepath.Base(os.Args[0]), "datool") {
		log.Error("DEPRECATED: 'datool' binary has been renamed to 'anytrusttool' and will be removed in a future release. Please update your scripts and configurations.")
	}
	args := os.Args
	if len(args) < 2 {
		panic("Usage: anytrusttool [client|keygen|generatehash|dumpkeyset] ...")
	}

	var err error
	switch strings.ToLower(args[1]) {
	case "client":
		err = startClient(args[2:])
	case "keygen":
		err = startKeyGen(args[2:])
	case "generatehash":
		err = generateHash(args[2])
	case "dumpkeyset":
		err = dumpKeyset(args[2:])
	default:
		panic(fmt.Sprintf("Unknown tool '%s' specified, valid tools are 'client', 'keygen', 'generatehash'", args[1]))
	}
	if err != nil {
		panic(err)
	}
}

// datool client ...

func startClient(args []string) error {
	switch strings.ToLower(args[0]) {
	case "rpc":
		switch strings.ToLower(args[1]) {
		case "store":
			return startClientStore(args[2:])
		default:
			return fmt.Errorf("datool client rpc '%s' not supported, valid arguments are 'store'", args[1])

		}
	case "rest":
		switch strings.ToLower(args[1]) {
		case "getbyhash":
			return startRESTClientGetByHash(args[2:])
		default:
			return fmt.Errorf("datool client rest '%s' not supported, valid argument is 'getByHash'", args[1])
		}

	}
	return fmt.Errorf("datool client '%s' not supported, valid arguments are 'rpc' and 'rest'", args[0])

}

// datool client rpc store

type ClientStoreConfig struct {
	Message                 string                   `koanf:"message"`
	RandomMessageSize       int                      `koanf:"random-message-size"`
	AnyTrustRetentionPeriod time.Duration            `koanf:"anytrust-retention-period"`
	SigningKey              string                   `koanf:"signing-key"`
	SigningWallet           string                   `koanf:"signing-wallet"`
	SigningWalletPassword   string                   `koanf:"signing-wallet-password"`
	RPCClient               anytrust.RPCClientConfig `koanf:"rpc-client"`
}

func parseClientStoreConfig(args []string) (*ClientStoreConfig, error) {
	f := pflag.NewFlagSet("datool client store", pflag.ContinueOnError)
	f.String("message", "", "message to send")
	f.Int("random-message-size", 0, "send a message of a specified number of random bytes")
	f.String("signing-key", "", "ecdsa private key to sign the message with, treated as a hex string if prefixed with 0x otherwise treated as a file; if not specified the message is not signed")
	f.String("signing-wallet", "", "wallet containing ecdsa key to sign the message with")
	f.String("signing-wallet-password", genericconf.PASSWORD_NOT_SET, "password to unlock the wallet, if not specified the user is prompted for the password")
	f.Duration("anytrust-retention-period", 24*time.Hour, "The period which AnyTrust nodes are requested to retain the stored batches.")
	anytrust.RPCClientConfigAddOptions("rpc-client", f)

	k, err := confighelpers.BeginCommonParse(context.Background(), f, args)
	if err != nil {
		return nil, err
	}

	var config ClientStoreConfig
	if err := confighelpers.EndCommonParse(k, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

func startClientStore(args []string) error {
	config, err := parseClientStoreConfig(args)
	if err != nil {
		return err
	}

	var signer signature.DataSignerFunc
	if config.SigningKey != "" {
		var privateKey *ecdsa.PrivateKey
		if config.SigningKey[:2] == "0x" {
			privateKey, err = crypto.HexToECDSA(config.SigningKey[2:])
			if err != nil {
				return err
			}
		} else {
			privateKey, err = crypto.LoadECDSA(config.SigningKey)
			if err != nil {
				return err
			}
		}
		signer = signature.DataSignerFromPrivateKey(privateKey)
	} else if config.SigningWallet != "" {
		walletConf := &genericconf.WalletConfig{
			Pathname:      config.SigningWallet,
			Password:      config.SigningWalletPassword,
			PrivateKey:    "",
			Account:       "",
			OnlyCreateKey: false,
		}
		_, signer, err = util.OpenWallet("datool", walletConf, nil)
		if err != nil {
			return err
		}
	}

	client, err := anytrust.NewRPCClient(&config.RPCClient, signer)
	if err != nil {
		return err
	}

	ctx := context.Background()
	var cert *anytrustutil.DataAvailabilityCertificate

	if config.RandomMessageSize > 0 {
		message := make([]byte, config.RandomMessageSize)
		_, err = rand.Read(message)
		if err != nil {
			return err
		}
		// #nosec G115
		cert, err = client.Store(ctx, message, uint64(time.Now().Add(config.AnyTrustRetentionPeriod).Unix()))
	} else if len(config.Message) > 0 {
		// #nosec G115
		cert, err = client.Store(ctx, []byte(config.Message), uint64(time.Now().Add(config.AnyTrustRetentionPeriod).Unix()))
	} else {
		return errors.New("--message or --random-message-size must be specified")
	}

	if err != nil {
		return err
	}

	serializedCert := anytrustutil.Serialize(cert)
	fmt.Printf("Hex Encoded Cert: %s\n", hexutil.Encode(serializedCert))
	fmt.Printf("Hex Encoded Data Hash: %s\n", hexutil.Encode(cert.DataHash[:]))

	return nil
}

// datool client rest getbyhash

type RESTClientGetByHashConfig struct {
	URL      string `koanf:"url"`
	DataHash string `koanf:"data-hash"`
}

func parseRESTClientGetByHashConfig(args []string) (*RESTClientGetByHashConfig, error) {
	f := pflag.NewFlagSet("datool client retrieve", pflag.ContinueOnError)
	f.String("url", "http://localhost:9877", "URL of AnyTrust server to connect to.")
	f.String("data-hash", "", "hash of the message to retrieve, if starts with '0x' it's treated as hex encoded, otherwise base64 encoded")

	k, err := confighelpers.BeginCommonParse(context.Background(), f, args)
	if err != nil {
		return nil, err
	}

	var config RESTClientGetByHashConfig
	if err := confighelpers.EndCommonParse(k, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

func startRESTClientGetByHash(args []string) error {
	config, err := parseRESTClientGetByHashConfig(args)
	if err != nil {
		return err
	}

	client, err := anytrust.NewRestfulClientFromURL(config.URL)
	if err != nil {
		return err
	}

	var decodedHash []byte
	if strings.HasPrefix(config.DataHash, "0x") {
		decodedHash, err = hexutil.Decode(config.DataHash)
		if err != nil {
			return err
		}
	} else {
		hashDecoder := base64.NewDecoder(base64.StdEncoding, bytes.NewReader([]byte(config.DataHash)))
		decodedHash, err = io.ReadAll(hashDecoder)
		if err != nil {
			return err
		}
	}

	ctx := context.Background()
	message, err := client.GetByHash(ctx, common.BytesToHash(decodedHash))
	if err != nil {
		return err
	}
	fmt.Printf("Message: %s\n", message)
	return nil
}

// anytrust keygen

type KeyGenConfig struct {
	Dir string
	// ECDSA mode.
	ECDSA bool `koanf:"ecdsa"`
	// Wallet mode.
	Wallet bool `koanf:"wallet"`
}

func parseKeyGenConfig(args []string) (*KeyGenConfig, error) {
	f := pflag.NewFlagSet("datool keygen", pflag.ContinueOnError)
	f.String("dir", "", "the directory to generate the keys in")
	f.Bool("ecdsa", false, "generate an ECDSA keypair instead of BLS")
	f.Bool("wallet", false, "generate the ECDSA keypair in a wallet file")

	k, err := confighelpers.BeginCommonParse(context.Background(), f, args)
	if err != nil {
		return nil, err
	}

	var config KeyGenConfig
	if err := confighelpers.EndCommonParse(k, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

func startKeyGen(args []string) error {
	config, err := parseKeyGenConfig(args)
	if err != nil {
		return err
	}

	if !config.ECDSA {
		_, _, err = anytrust.GenerateAndStoreKeys(config.Dir)
		if err != nil {
			return err
		}
		return nil
	} else if !config.Wallet {
		return anytrust.GenerateAndStoreECDSAKeys(config.Dir)
	} else {
		walletConf := &genericconf.WalletConfig{
			Pathname:      config.Dir,
			Password:      genericconf.PASSWORD_NOT_SET, // This causes a prompt for the password
			PrivateKey:    "",
			Account:       "",
			OnlyCreateKey: true,
		}
		_, _, err = util.OpenWallet("datool", walletConf, nil)
		if err != nil && strings.Contains(fmt.Sprint(err), "wallet key created") {
			return nil
		}
		return err
	}
}

func generateHash(message string) error {
	fmt.Printf("Hex Encoded Data Hash: %s\n", hexutil.Encode(tree.HashBytes([]byte(message))))
	return nil
}

func parseDumpKeyset(args []string) (*DumpKeysetConfig, error) {
	f := pflag.NewFlagSet("dump keyset", pflag.ContinueOnError)

	anytrust.AggregatorConfigAddOptions("keyset", f)
	genericconf.ConfConfigAddOptions("conf", f)

	k, err := confighelpers.BeginCommonParse(context.Background(), f, args)
	if err != nil {
		return nil, err
	}

	if err = anytrust.FixKeysetCLIParsing("keyset.backends", k); err != nil {
		return nil, err
	}

	var config DumpKeysetConfig
	if err := confighelpers.EndCommonParse(k, &config); err != nil {
		return nil, err
	}

	if config.Conf.Dump {
		c, err := k.Marshal(json.Parser())
		if err != nil {
			return nil, fmt.Errorf("unable to marshal config file to JSON: %w", err)
		}

		fmt.Println(string(c))
		os.Exit(0)
	}

	if config.Keyset.AssumedHonest == 0 {
		return nil, errors.New("--keyset.assumed-honest must be set")
	}
	if config.Keyset.Backends == nil {
		return nil, errors.New("--keyset.backends must be set")
	}

	return &config, nil
}

// anytrust keygen

type DumpKeysetConfig struct {
	Keyset anytrust.AggregatorConfig `koanf:"keyset"`
	Conf   genericconf.ConfConfig    `koanf:"conf"`
}

func dumpKeyset(args []string) error {
	config, err := parseDumpKeyset(args)
	if err != nil {
		return err
	}

	// Disable chunked store since dumpKeyset doesn't need to store data,
	// it only needs to read public keys to compute the keyset hash.
	// Chunked store requires a signer which is not available here.
	config.Keyset.RPCClient.EnableChunkedStore = false

	services, err := anytrust.ParseServices(config.Keyset, nil)
	if err != nil {
		return err
	}

	// #nosec G115
	keysetHash, keysetBytes, err := anytrust.KeysetHashFromServices(services, uint64(config.Keyset.AssumedHonest))
	if err != nil {
		return err
	}

	fmt.Printf("Keyset: %s\n", hexutil.Encode(keysetBytes))
	fmt.Printf("KeysetHash: %s\n", hexutil.Encode(keysetHash[:]))

	return err
}
