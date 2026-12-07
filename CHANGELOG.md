# Changelog

## [0.12.0](https://github.com/ChainSafe/canton-middleware/compare/v0.11.1...v0.12.0) (2026-12-07)


### Features

* **indexer:** reconcile indexer state with the ledger ([#434](https://github.com/ChainSafe/canton-middleware/issues/434)) ([77159bf](https://github.com/ChainSafe/canton-middleware/commit/77159bf4d2244082abcca4aad702f1d6bee9d248))


### Bug Fixes

* **ethrpc:** reject transfers finer than Canton's 10 decimals ([#440](https://github.com/ChainSafe/canton-middleware/issues/440)) ([39f48d3](https://github.com/ChainSafe/canton-middleware/commit/39f48d38eda08c6e875d1da51b89750c8704cf47))
* **token:** USDCx totalSupply from the registry ([#436](https://github.com/ChainSafe/canton-middleware/issues/436)) ([444737e](https://github.com/ChainSafe/canton-middleware/commit/444737e43413f5c4abe33ca90ae96ca0bb61830d))

## [0.11.1](https://github.com/ChainSafe/canton-middleware/compare/v0.11.0...v0.11.1) (2026-12-07)


### Bug Fixes

* **ethrpc:** apply eth_getLogs address, topic and blockHash filters ([#402](https://github.com/ChainSafe/canton-middleware/issues/402)) ([a9c3211](https://github.com/ChainSafe/canton-middleware/commit/a9c3211b9676f849b12059e7dba2490d8a8e7633))
* **relayer:** complete released withdrawals on Canton ([#424](https://github.com/ChainSafe/canton-middleware/issues/424)) ([b38f014](https://github.com/ChainSafe/canton-middleware/commit/b38f014a650ffd29173fbb31f7aa72d1f784f940))
* **relayer:** confirm withdrawal releases ([#421](https://github.com/ChainSafe/canton-middleware/issues/421)) ([cfb13b3](https://github.com/ChainSafe/canton-middleware/commit/cfb13b3289b4febc0c323f12307255d69edaca1d))
* **relayer:** don't drop events at offset boundaries ([#423](https://github.com/ChainSafe/canton-middleware/issues/423)) ([6050da7](https://github.com/ChainSafe/canton-middleware/commit/6050da79aea8d951e485df70970ef95c8d8fc823))
* **relayer:** finish half-processed deposits ([#422](https://github.com/ChainSafe/canton-middleware/issues/422)) ([647847f](https://github.com/ChainSafe/canton-middleware/commit/647847f8582b9877d7b310737698ea00312035ba))
* **relayer:** mint deposits at Canton's precision ([#435](https://github.com/ChainSafe/canton-middleware/issues/435)) ([c47d0df](https://github.com/ChainSafe/canton-middleware/commit/c47d0dfc1d2ab6dd84966f06f87cedebc694d19b))

## [0.11.0](https://github.com/ChainSafe/canton-middleware/compare/v0.10.0...v0.11.0) (2026-11-25)


### Features

* **deploy:** Kubernetes manifests for the API server, indexer and relayer ([#399](https://github.com/ChainSafe/canton-middleware/issues/399)) ([8673cf2](https://github.com/ChainSafe/canton-middleware/commit/8673cf2e7a1cdc9df785a795dc2a5565a49dc175))


### Bug Fixes

* **ci:** restore formatting-safe dev autodeploy PRs ([#394](https://github.com/ChainSafe/canton-middleware/issues/394)) ([bf14ec9](https://github.com/ChainSafe/canton-middleware/commit/bf14ec9882844aee71773b8382c7cda34bbfb378))

## [0.10.0](https://github.com/ChainSafe/canton-middleware/compare/v0.9.1...v0.10.0) (2026-11-02)


### Features

* **ethrpc:** Canton update ID on receipts ([#392](https://github.com/ChainSafe/canton-middleware/issues/392)) ([a676e19](https://github.com/ChainSafe/canton-middleware/commit/a676e192c2c2a075123d3c6d231cb295fadde185))
* **ethrpc:** report release version ([#391](https://github.com/ChainSafe/canton-middleware/issues/391)) ([00a42a3](https://github.com/ChainSafe/canton-middleware/commit/00a42a3b6a3456a300ebab7b40e2d01adaeaa1ad))

## [0.9.1](https://github.com/ChainSafe/canton-middleware/compare/v0.9.0...v0.9.1) (2026-10-07)


### Bug Fixes

* **ethrpc:** EVM-compatible block responses and eth_getLogs block tags ([#384](https://github.com/ChainSafe/canton-middleware/issues/384)) ([0e8aad0](https://github.com/ChainSafe/canton-middleware/commit/0e8aad08f6b52b388b16c6e9f9d9d1e82f8c1770))

## [0.9.0](https://github.com/ChainSafe/canton-middleware/compare/v0.8.0...v0.9.0) (2026-08-20)


### Features

* auth primitives - JWT/SIWE (pkg/auth/jwt) ([#352](https://github.com/ChainSafe/canton-middleware/issues/352)) ([9da74c3](https://github.com/ChainSafe/canton-middleware/commit/9da74c3180bc308dedb4d7338deee6b7048568ce))
* auth SIWE login service + config ([#353](https://github.com/ChainSafe/canton-middleware/issues/353)) ([1aea1e5](https://github.com/ChainSafe/canton-middleware/commit/1aea1e5b1d6dfc9d46175c51f8cc89483181a5f4))
* gate read endpoints + e2e ([#354](https://github.com/ChainSafe/canton-middleware/issues/354)) ([9fb5f48](https://github.com/ChainSafe/canton-middleware/commit/9fb5f48150ab27afd62c3f661618e344cba941da))
* outbound transfer authorization ([#348](https://github.com/ChainSafe/canton-middleware/issues/348)) ([74037b9](https://github.com/ChainSafe/canton-middleware/commit/74037b97f51af988ab8302caa028cebb41306240))


### Bug Fixes

* **ci:** point the devnet deploy at the app-chart values files ([#378](https://github.com/ChainSafe/canton-middleware/issues/378)) ([4659d4b](https://github.com/ChainSafe/canton-middleware/commit/4659d4b1189b2498f021737eb122ab732054236c))

## [0.8.0](https://github.com/ChainSafe/canton-middleware/compare/v0.7.0...v0.8.0) (2026-07-15)


### Features

* **api:** transfer history + outgoing/expired endpoints ([#331](https://github.com/ChainSafe/canton-middleware/issues/331)) ([1cd3f5f](https://github.com/ChainSafe/canton-middleware/commit/1cd3f5f0c6c97563b4194e388410b5cf2aed6879))
* **api:** transfer to external party via party id ([#324](https://github.com/ChainSafe/canton-middleware/issues/324)) ([a0268a0](https://github.com/ChainSafe/canton-middleware/commit/a0268a012c0e728a8d6a1a05ffe7dc4741de456c))
* canceled status for withdrawn transfer offers ([#346](https://github.com/ChainSafe/canton-middleware/issues/346)) ([428e725](https://github.com/ChainSafe/canton-middleware/commit/428e725352ae6ae1c04966163da6fd19d850d4d1))
* claim back expired offers ([#339](https://github.com/ChainSafe/canton-middleware/issues/339)) ([b1e6361](https://github.com/ChainSafe/canton-middleware/commit/b1e6361f82a9865f459aa3d8fe9d39db40a1cb3a))
* configurable transfer validity ([#334](https://github.com/ChainSafe/canton-middleware/issues/334)) ([2115077](https://github.com/ChainSafe/canton-middleware/commit/211507756121e6bdcf671742a6be0f4b217a484e))
* exclude offer-locked holdings from indexed balances ([#340](https://github.com/ChainSafe/canton-middleware/issues/340)) ([8a39cc8](https://github.com/ChainSafe/canton-middleware/commit/8a39cc807b71da9c51f8a60e85219193fcc2c9b9))
* **indexer:** generalized transfers table ([#330](https://github.com/ChainSafe/canton-middleware/issues/330)) ([ccb5d76](https://github.com/ChainSafe/canton-middleware/commit/ccb5d76922d3ab946d563f588ac7806327eafb51))
* ledger tx id on offer-based transfers ([#347](https://github.com/ChainSafe/canton-middleware/issues/347)) ([83d4116](https://github.com/ChainSafe/canton-middleware/commit/83d4116f21aa3923ecb547eb42cd741dfb83c5a6))
* **relayer:** persist eth scan progress ([#344](https://github.com/ChainSafe/canton-middleware/issues/344)) ([123a84a](https://github.com/ChainSafe/canton-middleware/commit/123a84a433664f6fd58fa3a545b51fe7b89c568d))
* validate transfer recipient party ([#362](https://github.com/ChainSafe/canton-middleware/issues/362)) ([924c9d3](https://github.com/ChainSafe/canton-middleware/commit/924c9d32033d479b4b53c713822f8f73f0bd6850))


### Bug Fixes

* **relayer:** reconnect Canton stream on EOF ([#343](https://github.com/ChainSafe/canton-middleware/issues/343)) ([b20e2dc](https://github.com/ChainSafe/canton-middleware/commit/b20e2dc1690ede0fe0c5394332452cf494699a30))

## [0.7.0](https://github.com/ChainSafe/canton-middleware/compare/v0.6.0...v0.7.0) (2026-06-22)


### Features

* verify and log TokenTransferEvent in ProcessDepositAndMint ([#325](https://github.com/ChainSafe/canton-middleware/issues/325)) ([d94e679](https://github.com/ChainSafe/canton-middleware/commit/d94e679cfffd4c2e665fbf9bf342fdaf8ca194b2))

## [0.6.0](https://github.com/ChainSafe/canton-middleware/compare/v0.5.3...v0.6.0) (2026-06-17)


### Features

* admin whitelist API ([#313](https://github.com/ChainSafe/canton-middleware/issues/313)) ([a798ad4](https://github.com/ChainSafe/canton-middleware/commit/a798ad4b0b48f5b08a951e527e309bbcfed66c09))
* gate eth_sendRawTransaction behind the whitelist ([#305](https://github.com/ChainSafe/canton-middleware/issues/305)) ([e23ed70](https://github.com/ChainSafe/canton-middleware/commit/e23ed703388cbae8bfe235cb4e403763352f49e4))

## [0.5.3](https://github.com/ChainSafe/canton-middleware/compare/v0.5.2...v0.5.3) (2026-06-12)


### Bug Fixes

* **ethrpc:** persist failed transaction receipts as status=0 ([#309](https://github.com/ChainSafe/canton-middleware/issues/309)) ([6dfca79](https://github.com/ChainSafe/canton-middleware/commit/6dfca796f52b8865b444626900898c9e0e5ea971))

## [0.5.2](https://github.com/ChainSafe/canton-middleware/compare/v0.5.1...v0.5.2) (2026-06-09)


### Bug Fixes

* **relayer:** chunk eth log queries and honor configured start block ([#306](https://github.com/ChainSafe/canton-middleware/issues/306)) ([b0dc75f](https://github.com/ChainSafe/canton-middleware/commit/b0dc75f7180faec0f777f7d514ff6094bff84624))

## [0.5.1](https://github.com/ChainSafe/canton-middleware/compare/v0.5.0...v0.5.1) (2026-06-08)


### Bug Fixes

* **ethrpc:** report zero native balance and gas ([#304](https://github.com/ChainSafe/canton-middleware/issues/304)) ([6d552df](https://github.com/ChainSafe/canton-middleware/commit/6d552df23cfb0e93d9830c4e4d4ef1ab59920201))
* run all server goroutines under one errgroup ([#303](https://github.com/ChainSafe/canton-middleware/issues/303)) ([16ffa3e](https://github.com/ChainSafe/canton-middleware/commit/16ffa3e67b57909dd1de80e14b4d3e5b880b20f2))
* serve /health at the configured health_check_url ([#301](https://github.com/ChainSafe/canton-middleware/issues/301)) ([9a5ccbd](https://github.com/ChainSafe/canton-middleware/commit/9a5ccbd023c37b9fb013e68b5936f74a085f981f))
* stop running balance reconciler in the API server ([#300](https://github.com/ChainSafe/canton-middleware/issues/300)) ([f9de530](https://github.com/ChainSafe/canton-middleware/commit/f9de53035004de3c17b9e445052fad83f6fd4379))

## [0.5.0](https://github.com/ChainSafe/canton-middleware/compare/v0.4.2...v0.5.0) (2026-06-08)


### Features

* api and indexer instrumented with metrics ([#221](https://github.com/ChainSafe/canton-middleware/issues/221)) ([6dd9d7d](https://github.com/ChainSafe/canton-middleware/commit/6dd9d7d208d26380913b186cb05cdfef593596f5))
* **ci:** add release-please workflow with reusable docker build ([#288](https://github.com/ChainSafe/canton-middleware/issues/288)) ([1f95bf2](https://github.com/ChainSafe/canton-middleware/commit/1f95bf2434bdb8c7b086ad641c4248233e32b912))
* **ci:** use GraphQL createCommitOnBranch for signed commits ([#286](https://github.com/ChainSafe/canton-middleware/issues/286)) ([38ad918](https://github.com/ChainSafe/canton-middleware/commit/38ad9183624a0d643e703946f1910dc6ca2479ae))
* **metric:** instrument submitter ([#295](https://github.com/ChainSafe/canton-middleware/issues/295)) ([57602c1](https://github.com/ChainSafe/canton-middleware/commit/57602c1b4214bf8f620980763d9416674b883a54))
* **metrics:** eth rpc instrumented ([#297](https://github.com/ChainSafe/canton-middleware/issues/297)) ([9a0044e](https://github.com/ChainSafe/canton-middleware/commit/9a0044e4af2ed25c661b316f6df4ebfa0acde0dd))
* **metrics:** instrument accept worker ([#299](https://github.com/ChainSafe/canton-middleware/issues/299)) ([661d817](https://github.com/ChainSafe/canton-middleware/commit/661d81707ff1f5b12e826df8fa577db587357930))


### Bug Fixes

* **relayer:** minimize eth_getLogs requests limit ([#289](https://github.com/ChainSafe/canton-middleware/issues/289)) ([3731441](https://github.com/ChainSafe/canton-middleware/commit/373144155c6a2bba691de8d61132be5a47d8dad4))
