// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
)

func main() {
	const keyID = "preview-lab"
	if len(os.Args) < 3 {
		log.Fatal("usage: token init DIR | token mint DIR NAMESPACE SANDBOX UID PORT")
	}
	dir := os.Args[2]
	keyFile := filepath.Join(dir, "token.key")
	if os.Args[1] == "init" && len(os.Args) == 3 {
		pub, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(keyFile, private, 0600); err != nil {
			log.Fatal(err)
		}
		verification := fmt.Sprintf(`{"keys":[{"kid":%q,"publicKey":%q}]}`, keyID, base64.RawURLEncoding.EncodeToString(pub))
		if err := os.WriteFile(filepath.Join(dir, "verification.json"), []byte(verification), 0600); err != nil {
			log.Fatal(err)
		}
		return
	}
	if os.Args[1] != "mint" || len(os.Args) != 7 {
		log.Fatal("usage: token init DIR | token mint DIR NAMESPACE SANDBOX UID PORT")
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		log.Fatal(err)
	}
	if len(key) != ed25519.PrivateKeySize {
		log.Fatal("invalid Ed25519 signing key")
	}
	port, err := strconv.Atoi(os.Args[6])
	if err != nil {
		log.Fatal(err)
	}
	token, err := authz.MintScopedTokenV2Preview(ed25519.PrivateKey(key), keyID, os.Args[3], os.Args[4], os.Args[5], port, 10*time.Minute)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(token)
}
