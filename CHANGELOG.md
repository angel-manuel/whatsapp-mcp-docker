# Changelog

## [0.10.2](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.10.1...v0.10.2) (2026-12-25)


### Bug Fixes

* **cache:** keep a time for synced chats with no stored rows ([bf18aa3](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/bf18aa341d7d84d6a67b8230cfb5cf394d300576))
* **mcptools:** read the chat preview from the newest stored message ([9b4485f](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/9b4485f52a52e7ffe32b88382114defe25c4f1fe))
* **mcptools:** read the chat preview from the newest stored message ([6551b6a](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/6551b6a7e628695f80ba1dfaead1236c315ea3e2))

## [0.10.1](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.10.0...v0.10.1) (2026-12-25)


### Bug Fixes

* **cache:** copy contacts from whatsmeow's store ([6a890ea](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/6a890ea3f0c460173dbff1a3d9291864e40d3ab4))
* **cache:** copy contacts from whatsmeow's store ([7dce9c6](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/7dce9c6ef7e373bc93a0f99be20b1c624cfa0fdd))
* **deps:** bump github.com/mark3labs/mcp-go ([c7f6b6c](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/c7f6b6c341164585f514f4a19dae71d27531ccab))
* **deps:** bump github.com/mark3labs/mcp-go from 1.9.0 to 1.10.0 in the go-dependencies group ([7126615](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/712661595c06efb5c7109bf5e8418de3b861f51f))

## [0.10.0](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.9.0...v0.10.0) (2026-12-24)


### ⚠ BREAKING CHANGES

* GET /sessions and DELETE /sessions/{id} are 404 unless OPERATOR_KEY is set, and then take Authorization: Bearer <OPERATOR_KEY> instead of X-Gateway-Key. /healthz reports session counts only to that bearer.

### Features

* optional OPERATOR_KEY for the session admin routes ([15ed6b6](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/15ed6b635f90725673f6ae4cc34da93fb39ba271))
* personal mode, one session behind AUTH_TOKEN ([f9b4d73](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/f9b4d73e46b2d08da1e62db2d7277dd3314f1ea7))
* personal mode, one session behind AUTH_TOKEN ([c4c80c2](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/c4c80c23d244836b1ffcc14c0816f5cd7e8e5851))
* serve the session admin routes only with OPERATOR_KEY ([42cc3d5](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/42cc3d5de826a4890c846e338952fdec8fbb8601))
* wait for the instance lock instead of exiting ([56fd050](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/56fd050f7948c496848a17db2aac07cd8a61f816))
* wait for the instance lock instead of exiting ([6748c2c](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/6748c2c27523e55f589d98949da46daae12697e9))


### Bug Fixes

* **deps:** bump github.com/mark3labs/mcp-go ([bf1c217](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/bf1c21762f9c494b0d291169f3ec5e6b06770d62))
* **deps:** bump github.com/mark3labs/mcp-go from 1.8.0 to 1.9.0 in the go-dependencies group ([427167e](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/427167e6b47f23c0c0db74fadd681d9b8789489b))
* **deps:** bump golang.org/x/crypto ([404e28c](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/404e28c982e50dfa14d03bcb309f030b9dde4cd9))
* **deps:** bump golang.org/x/crypto from 0.61.0 to 0.62.0 in the crypto group ([07c9294](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/07c92942d1a50c405417ef9a63db10b7c1fefb99))
* **deps:** bump whatsmeow to restore connectivity (405 client outdated) ([7f95af1](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/7f95af1eafdf2532b2644d1d25dc2cd2ea90a156))
* **deps:** bump whatsmeow to restore connectivity (405 client outdated) ([c6ca89a](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/c6ca89a68e1c3b9b794b294c2cf12ba175f1565f))
* keep cached messages when upgrading from 0.7 or earlier ([5bd31cf](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/5bd31cfe108391864053a4b974e1f4471116cbba))

## [0.9.0](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.8.0...v0.9.0) (2026-12-15)


### ⚠ BREAKING CHANGES

* ADMIN_TOKEN is removed (setting it is a fatal startup error) and GATEWAY_KEY is required in HTTP mode; every client must send X-Gateway-Key. POST /sessions is gone (410): sessions are created by the first POST /mcp with a new token. MAX_SESSIONS overflow is now 503 instead of 409. Existing 0.8 sessions and tokens keep working. See "Upgrading from 0.8" in README.md.

### Features

* implicit sessions behind a mandatory gateway key ([7b57f68](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/7b57f681fd5b20f239a0b68a41c6555a53e2b4e5))


### Bug Fixes

* **deps:** bump github.com/mark3labs/mcp-go ([dca4097](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/dca4097a85de90b1fc4af32455ddec38a1833350))
* **deps:** bump github.com/mark3labs/mcp-go from 1.7.0 to 1.8.0 in the go-dependencies group ([80581d2](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/80581d2f8c4ca9abda28534ac81c7d71e71c602f))
* **deps:** bump the base-images group with 2 updates ([74e2b4c](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/74e2b4c6c3cafed266e4cd7a306e2ac4f8329268))
* **deps:** bump the base-images group with 2 updates ([1c16fcc](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/1c16fcc32ecbcbcdca33cacbdccd23e127096226))
* **deps:** bump the crypto group across 1 directory with 3 updates ([78837cc](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/78837ccca6a295ee6257ba2f1c5555acb3200887))
* **deps:** bump the crypto group across 1 directory with 3 updates ([e39db18](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/e39db18bf929b3c45dbb4e6d6107835e0be3deb4))
* **deps:** bump the go-dependencies group across 1 directory with 4 updates ([8f7d2d2](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/8f7d2d2b3bb03c437df0951b8889d081eb4d14f3))
* **deps:** bump the go-dependencies group across 1 directory with 4 updates ([0d2dc5a](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/0d2dc5a6c06c04c00e0fb7ee82908ec9fd6852dc))
* **deps:** Go 1.27.5 and x/net 0.64.0 for govulncheck ([3f47e56](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/3f47e564d942d4f2967790b391b8f8788169d394))
* **deps:** Go 1.27.5 and x/net 0.64.0 for govulncheck ([2a7d5c0](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/2a7d5c0715df67310246a9a8b95f4054a663dd1e))

## [0.8.0](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.7.4...v0.8.0) (2026-11-09)


### ⚠ BREAKING CHANGES

* existing cache.db files from the old migration system are dropped and rebuilt empty on first start (the cache re-syncs from WhatsApp).

### Features

* optional Postgres backend via DATABASE_URL ([ae1aac0](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/ae1aac0585b58449f017c194125e041f40140829))
* optional Postgres backend via DATABASE_URL ([c7a8321](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/c7a8321183e733dd0a0a0abb630413f89e0a62fe))

## [0.7.4](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.7.3...v0.7.4) (2026-11-09)


### Bug Fixes

* **deps:** bump the go-dependencies group across 1 directory with 2 updates ([8a9de9c](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/8a9de9c3649048ea6031cd7592cdb21c561879a1))
* **deps:** bump the go-dependencies group across 1 directory with 2 updates ([c25b223](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/c25b2237ea571f5d01041fdb4a2d9fb987082e26))

## [0.7.3](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.7.2...v0.7.3) (2026-08-31)


### Bug Fixes

* **deps:** bump the base-images group with 3 updates ([2221aac](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/2221aac65029bc8d30b585512240cf1d582099bf))
* **deps:** bump the go-dependencies group with 2 updates ([2f5f01f](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/2f5f01f04180c128e600ff33cb8822e6ba0994ec))

## [0.7.2](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.7.1...v0.7.2) (2026-08-31)


### Bug Fixes

* **deps:** bump whatsmeow to restore connectivity (405 client outdated) ([3b0ff90](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/3b0ff904ba5c37e83ccdf83ed12c33c739f9c340))
* **deps:** bump whatsmeow to restore connectivity (405 client outdated) ([03a646b](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/03a646bb5be80cd6848ceff47014b7718adcc1e4))
* **gate:** let cache-backed reads answer while the socket is down ([14ee8e6](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/14ee8e68c22816c9dbb1cc8b61d96019f4f28394))
* **gate:** let cache-backed reads answer while the socket is down ([2facea6](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/2facea660ab8f8eb5620c42b03ea3cc90a72fdea))

## [0.7.1](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.7.0...v0.7.1) (2026-08-31)


### Bug Fixes

* **pairing:** split not_paired from not_connected, log whatsmeow, gate healthz ([08e1079](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/08e1079bef802f2e3cb6e291afd09e5597bcab03))
* **pairing:** split not_paired from not_connected, log whatsmeow, gate healthz ([5550198](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/555019814f59a52eb0d31c221246a3c06942a33c))

## [0.7.0](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.6.0...v0.7.0) (2026-08-14)


### Features

* **tools:** account status, presence, disappearing timers and read receipts ([7ba7433](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/7ba7433356530d228ca758bd6dd88dd73bad559b))
* **tools:** add account status, presence, timer and read-receipt tools ([a7a5ee3](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/a7a5ee31b604b6b77cf5b3e724fe0b4d59256ba0))
* **tools:** add send_file and send_audio_message media sends ([77d77f5](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/77d77f5e4657d445b6d2b1fd90fb38548a06f6a0))
* **tools:** add send_file and send_audio_message media sends ([252cfd7](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/252cfd79894cca46be9887c38156ec0395299ba5))
* **tools:** add send_poll, vote_poll and get_poll_results ([e501088](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/e5010882b6aef151c335cd1dbf09488c4bd86901))
* **tools:** add send_poll, vote_poll and get_poll_results ([eb889cd](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/eb889cd7a7c1c9ce3aeeb0c98438b2ccb42fe5bb))
* **tools:** add send_reaction and ingest incoming reactions ([62e1dc5](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/62e1dc5b8c40e5f17d08fcff5ef2b5b0f6da5d25))
* **tools:** support WhatsApp message reactions ([f341e7e](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/f341e7eeae17ea77825c4d156a78ab6a34f9f4d9))


### Bug Fixes

* **polls:** close the gaps vet found in the poll surface ([f4ead0a](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/f4ead0aaf9694d01d07adcfd6172e6cb75da086e))
* **reactions:** address vet review findings ([0f83a69](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/0f83a69a6824b0947f5eb5ce8fec21ef9b2c7c39))
* **tools:** address vet review on the account/presence tools ([acbce34](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/acbce3403a4f2e77cb346f835537876835597fa1))


### Refactoring

* **media:** address vet review of the media send path ([a2fdeb4](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/a2fdeb4c6cfe9a13949e00299f958396840637e4))


### Documentation

* reconcile SUPPORTED/README/DOCKERHUB/REQUIREMENTS with the code ([cc3dc75](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/cc3dc756e09ef46b3a1a9ee15a10e5fea589faef))
* reconcile SUPPORTED/README/DOCKERHUB/REQUIREMENTS with the code ([bc61ecc](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/bc61ecc0149ae427348062ed9dbcc21f9e20cd13))

## [0.6.0](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.5.1...v0.6.0) (2026-08-11)


### Features

* **tools:** add resolve_jid and follow jid_aliases in get_contact_details ([58fbfac](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/58fbfac7b398b5548a8506ec4ec406088f09654a))
* **tools:** add resolve_jid and follow jid_aliases in get_contact_details ([5485071](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/54850710600ea53caf80315ec992014268f0d698))

## [0.5.1](https://github.com/angel-manuel/whatsapp-mcp-docker/compare/v0.5.0...v0.5.1) (2026-08-05)


### Bug Fixes

* **ci:** point release-please at the existing vX.Y.Z tag format ([87d6bca](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/87d6bca4365e6ed92d01d9e6bee521dccf4b4832))
* **ci:** point release-please at the existing vX.Y.Z tag format ([f4873d1](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/f4873d11ae4d639d2183081c6829b03d1389713f))
* **server:** return promptly when the MCP transport exits on its own ([4bea80b](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/4bea80b818b0926c1d63c5c85004a91629aaa518))
* **server:** return promptly when the MCP transport exits on its own ([3cd5348](https://github.com/angel-manuel/whatsapp-mcp-docker/commit/3cd53482c9fa818670e12f093320c8ecaacdf902))
