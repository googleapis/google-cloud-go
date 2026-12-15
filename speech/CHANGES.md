# Changes

## [1.39.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.38.1...speech/v1.39.0) (2026-12-15)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [1.38.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.38.0...speech/v1.38.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [1.38.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.37.0...speech/v1.38.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [1.37.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.36.0...speech/v1.37.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [1.36.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.35.0...speech/v1.36.0) (2026-07-13)


### Features

* **o11y:** Regenerate clients for LRO tracing ([#20107](https://github.com/googleapis/google-cloud-go/issues/20107)) ([779074e](https://github.com/googleapis/google-cloud-go/commit/779074edd267a26520bae459307660953129eb07))

## [1.35.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.35.0) (2026-05-07)

## [1.34.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.34.0) (2026-04-30)

## [1.33.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.33.0) (2026-04-13)

## [1.32.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.32.0) (2026-04-09)

## [1.31.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.31.0) (2026-04-02)

## [1.30.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.30.0) (2026-02-26)

### Features

* adds endpointing sensitivity to streaming recognition features ([b21a3b8](https://github.com/googleapis/google-cloud-go/commit/b21a3b8409f1af4f077be833949c1b6cc3e4c319))

## [1.29.0](https://github.com/googleapis/google-cloud-go/releases/tag/speech%2Fv1.29.0) (2026-01-08)

### Features

* add custom prompt config in the request and return prompt in the response ([d19e89c](https://github.com/googleapis/google-cloud-go/commit/d19e89cabf2fe93f95411bc2884a111568d5a5b0))
* update min_speaker_count and max_speaker_count to be optional ([d19e89c](https://github.com/googleapis/google-cloud-go/commit/d19e89cabf2fe93f95411bc2884a111568d5a5b0))

### Documentation

* Clarify that min_speaker_count and max_speaker_count in SpeakerDiarizationConfig are not currently used ([d19e89c](https://github.com/googleapis/google-cloud-go/commit/d19e89cabf2fe93f95411bc2884a111568d5a5b0))
* Update guidance on how to enable speaker diarization; to enable, set the diarization_config field to an empty SpeakerDiarizationConfig message ([d19e89c](https://github.com/googleapis/google-cloud-go/commit/d19e89cabf2fe93f95411bc2884a111568d5a5b0))

## [1.28.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.28.0...speech/v1.28.1) (2025-10-07)


### Bug Fixes

* **speech:** Upgrade gRPC service registration func ([bc93e83](https://github.com/googleapis/google-cloud-go/commit/bc93e83f566ff1ea7682d785f40f2422c3ad0ed6))

## [1.28.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.27.1...speech/v1.28.0) (2025-06-17)


### Features

* **speech:** Add denoiser related configuration ([9614487](https://github.com/googleapis/google-cloud-go/commit/96144875e01bfc8a59c2671c6eae87233710cef7))


### Documentation

* **speech:** Updated description of sample_rate_hertz ([9614487](https://github.com/googleapis/google-cloud-go/commit/96144875e01bfc8a59c2671c6eae87233710cef7))

## [1.27.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.27.0...speech/v1.27.1) (2025-04-15)


### Bug Fixes

* **speech:** Update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))

## [1.27.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.26.1...speech/v1.27.0) (2025-04-15)


### Features

* **speech:** Add ALAW support to RecognitionConfig ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))
* **speech:** Add new fields to CustomClass and PhraseSet.Phrase messages ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))
* **speech:** Deprecating speaker_tag (int) for speaker_label (string) ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))
* **speech:** Expose google.cloud.location.Locations API ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))
* **speech:** Make transcript_normalization field optional ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))


### Documentation

* **speech:** Miscellaneous clarifications ([dfdf404](https://github.com/googleapis/google-cloud-go/commit/dfdf404138728724aa6305c5c465ecc6fe5b1264))

## [1.26.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.26.0...speech/v1.26.1) (2025-03-13)


### Bug Fixes

* **speech:** Update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))

## [1.26.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.25.2...speech/v1.26.0) (2025-01-02)


### Features

* **speech:** Expand the set of supported explicit audio encodings ([8ebcc6d](https://github.com/googleapis/google-cloud-go/commit/8ebcc6d276fc881c3914b5a7af3265a04e718e45))


### Bug Fixes

* **speech:** Update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))


### Documentation

* **speech:** Updated ExplicitDecodingConfig documentation to reflect changes related to newly supported encodings ([8ebcc6d](https://github.com/googleapis/google-cloud-go/commit/8ebcc6d276fc881c3914b5a7af3265a04e718e45))

## [1.25.2](https://github.com/googleapis/google-cloud-go/compare/speech/v1.25.1...speech/v1.25.2) (2024-10-23)


### Bug Fixes

* **speech:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **speech:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([2b8ca4b](https://github.com/googleapis/google-cloud-go/commit/2b8ca4b4127ce3025c7a21cc7247510e07cc5625))

## [1.25.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.25.0...speech/v1.25.1) (2024-09-12)


### Bug Fixes

* **speech:** Bump dependencies ([2ddeb15](https://github.com/googleapis/google-cloud-go/commit/2ddeb1544a53188a7592046b98913982f1b0cf04))

## [1.25.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.24.1...speech/v1.25.0) (2024-08-20)


### Features

* **speech:** Add support for Go 1.23 iterators ([84461c0](https://github.com/googleapis/google-cloud-go/commit/84461c0ba464ec2f951987ba60030e37c8a8fc18))

## [1.24.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.24.0...speech/v1.24.1) (2024-08-08)


### Bug Fixes

* **speech:** Update google.golang.org/api to v0.191.0 ([5b32644](https://github.com/googleapis/google-cloud-go/commit/5b32644eb82eb6bd6021f80b4fad471c60fb9d73))

## [1.24.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.23.4...speech/v1.24.0) (2024-07-24)


### Features

* **speech:** Add locations metadata proto file ([1bb4c84](https://github.com/googleapis/google-cloud-go/commit/1bb4c846ec1ff37f394afb1684823ea76c18d16e))


### Bug Fixes

* **speech:** Update dependencies ([257c40b](https://github.com/googleapis/google-cloud-go/commit/257c40bd6d7e59730017cf32bda8823d7a232758))


### Documentation

* **speech:** Update the list of automatically detected encodings ([1bb4c84](https://github.com/googleapis/google-cloud-go/commit/1bb4c846ec1ff37f394afb1684823ea76c18d16e))
* **speech:** Update the maximum number of files that may be included in a BatchRecognizeRequest ([1bb4c84](https://github.com/googleapis/google-cloud-go/commit/1bb4c846ec1ff37f394afb1684823ea76c18d16e))

## [1.23.4](https://github.com/googleapis/google-cloud-go/compare/speech/v1.23.3...speech/v1.23.4) (2024-07-10)


### Bug Fixes

* **speech:** Bump google.golang.org/grpc@v1.64.1 ([8ecc4e9](https://github.com/googleapis/google-cloud-go/commit/8ecc4e9622e5bbe9b90384d5848ab816027226c5))

## [1.23.3](https://github.com/googleapis/google-cloud-go/compare/speech/v1.23.2...speech/v1.23.3) (2024-07-01)


### Bug Fixes

* **speech:** Bump google.golang.org/api@v0.187.0 ([8fa9e39](https://github.com/googleapis/google-cloud-go/commit/8fa9e398e512fd8533fd49060371e61b5725a85b))

## [1.23.2](https://github.com/googleapis/google-cloud-go/compare/speech/v1.23.1...speech/v1.23.2) (2024-06-26)


### Bug Fixes

* **speech:** Enable new auth lib ([b95805f](https://github.com/googleapis/google-cloud-go/commit/b95805f4c87d3e8d10ea23bd7a2d68d7a4157568))

## [1.23.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.23.0...speech/v1.23.1) (2024-05-01)


### Bug Fixes

* **speech:** Bump x/net to v0.24.0 ([ba31ed5](https://github.com/googleapis/google-cloud-go/commit/ba31ed5fda2c9664f2e1cf972469295e63deb5b4))

## [1.23.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.22.1...speech/v1.23.0) (2024-04-04)


### Features

* **speech:** Add `translation_config` in `RecognitionConfig` message ([#9699](https://github.com/googleapis/google-cloud-go/issues/9699)) ([dbcdfd7](https://github.com/googleapis/google-cloud-go/commit/dbcdfd7843be16573b1683466852242a84891456))

## [1.22.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.22.0...speech/v1.22.1) (2024-03-14)


### Bug Fixes

* **speech:** Update protobuf dep to v1.33.0 ([30b038d](https://github.com/googleapis/google-cloud-go/commit/30b038d8cac0b8cd5dd4761c87f3f298760dd33a))

## [1.22.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.21.1...speech/v1.22.0) (2024-02-26)


### Features

* **speech:** Add API for writing BatchRecognize transcripts in SRT and VTT formats ([3814ee3](https://github.com/googleapis/google-cloud-go/commit/3814ee3f27724ad0d02688ad86030b83e0a72fd4))

## [1.21.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.21.0...speech/v1.21.1) (2024-01-30)


### Bug Fixes

* **speech:** Enable universe domain resolution options ([fd1d569](https://github.com/googleapis/google-cloud-go/commit/fd1d56930fa8a747be35a224611f4797b8aeb698))

## [1.21.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.20.1...speech/v1.21.0) (2023-11-09)


### Features

* **speech:** Support MP3, TranscriptNormalization and SpeakerLabels in STT V1 API ([b44c4b3](https://github.com/googleapis/google-cloud-go/commit/b44c4b301a91e8d4d107be6056b49a8fbdac9003))

## [1.20.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.20.0...speech/v1.20.1) (2023-11-01)


### Bug Fixes

* **speech:** Bump google.golang.org/api to v0.149.0 ([8d2ab9f](https://github.com/googleapis/google-cloud-go/commit/8d2ab9f320a86c1c0fab90513fc05861561d0880))

## [1.20.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.19.2...speech/v1.20.0) (2023-10-31)


### Features

* **speech:** Add transcript normalization + m4a audio format support ([4d40180](https://github.com/googleapis/google-cloud-go/commit/4d40180da0557c2a2e9e2cb8b0509b429676bfc0))

## [1.19.2](https://github.com/googleapis/google-cloud-go/compare/speech/v1.19.1...speech/v1.19.2) (2023-10-26)


### Bug Fixes

* **speech:** Update grpc-go to v1.59.0 ([81a97b0](https://github.com/googleapis/google-cloud-go/commit/81a97b06cb28b25432e4ece595c55a9857e960b7))

## [1.19.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.19.0...speech/v1.19.1) (2023-10-12)


### Bug Fixes

* **speech:** Update golang.org/x/net to v0.17.0 ([174da47](https://github.com/googleapis/google-cloud-go/commit/174da47254fefb12921bbfc65b7829a453af6f5d))

## [1.19.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.18.0...speech/v1.19.0) (2023-07-18)


### Features

* **speech:** Promote to GA ([#8268](https://github.com/googleapis/google-cloud-go/issues/8268)) ([d9bb34f](https://github.com/googleapis/google-cloud-go/commit/d9bb34f1f83db94c4e07824b2158ff3c994821d8))

## [1.18.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.17.1...speech/v1.18.0) (2023-07-10)


### Features

* **speech:** Add `model` and `language_codes` fields in `RecognitionConfig` message + enable default `_` recognizer ([#8204](https://github.com/googleapis/google-cloud-go/issues/8204)) ([f41d56f](https://github.com/googleapis/google-cloud-go/commit/f41d56f2f5b1fa3d47be48874fece70136382a45))

## [1.17.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.17.0...speech/v1.17.1) (2023-06-20)


### Bug Fixes

* **speech:** REST query UpdateMask bug ([df52820](https://github.com/googleapis/google-cloud-go/commit/df52820b0e7721954809a8aa8700b93c5662dc9b))

## [1.17.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.16.0...speech/v1.17.0) (2023-05-30)


### Features

* **speech:** Update all direct dependencies ([b340d03](https://github.com/googleapis/google-cloud-go/commit/b340d030f2b52a4ce48846ce63984b28583abde6))

## [1.16.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.15.1...speech/v1.16.0) (2023-05-16)


### Features

* **speech:** Add processing strategy to batch recognition requests ([#7900](https://github.com/googleapis/google-cloud-go/issues/7900)) ([31421d5](https://github.com/googleapis/google-cloud-go/commit/31421d52c3bf3b7baa235fb6cb18bb8a786398df))

## [1.15.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.15.0...speech/v1.15.1) (2023-05-08)


### Bug Fixes

* **speech:** Update grpc to v1.55.0 ([1147ce0](https://github.com/googleapis/google-cloud-go/commit/1147ce02a990276ca4f8ab7a1ab65c14da4450ef))

## [1.15.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.14.1...speech/v1.15.0) (2023-03-22)


### Features

* **speech:** Add support for BatchRecognize ([c967961](https://github.com/googleapis/google-cloud-go/commit/c967961ed95750e173af0193ec8d0974471f43ff))


### Documentation

* **speech:** Fix the resource name format in comment for CreatePhraseSetRequest ([c967961](https://github.com/googleapis/google-cloud-go/commit/c967961ed95750e173af0193ec8d0974471f43ff))

## [1.14.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.14.0...speech/v1.14.1) (2023-02-14)


### Documentation

* **speech:** Clarified boost usage ([f1c3ec7](https://github.com/googleapis/google-cloud-go/commit/f1c3ec753259c5c5d083f1f06960f77327b7ca61))

## [1.14.0](https://github.com/googleapis/google-cloud-go/compare/speech-v1.13.0...speech/v1.14.0) (2023-01-26)


### Features

* **speech:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))
* **speech:** Added ABNF Grammars field in Speech Adaptation     * Added a new field to Speech Adaptation to specify ABNF grammar       definitions ([3115df4](https://github.com/googleapis/google-cloud-go/commit/3115df407cd4876d58c79e726308e9f229ceb6ed))
* **speech:** Added new fields to facilitate debugging * Added new field to Speech response proto, to give more information to indicate whether, or not, Biasing was applied (eg. did Biasing application timed out). * Added request_id to Speech response protos. ([bf75547](https://github.com/googleapis/google-cloud-go/commit/bf75547278ef342c79b958e886925da553b0bcc2))
* **speech:** Rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))
* **speech:** Rewrite signatures in terms of new types for betas ([9f303f9](https://github.com/googleapis/google-cloud-go/commit/9f303f9efc2e919a9a6bd828f3cdb1fcb3b8b390))
* **speech:** Start generating apiv2 ([#6891](https://github.com/googleapis/google-cloud-go/issues/6891)) ([1c7e02f](https://github.com/googleapis/google-cloud-go/commit/1c7e02f6871d3fbd5475a549405ba5b94fd28100))
* **speech:** Start generating proto message types ([563f546](https://github.com/googleapis/google-cloud-go/commit/563f546262e68102644db64134d1071fc8caa383))
* **speech:** Start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))


### Documentation

* **speech:** Clarify boost usage in Reference ([2359f92](https://github.com/googleapis/google-cloud-go/commit/2359f92ed3109415a3aed8d1feb15d1f360f3cd7))

## [1.13.0](https://github.com/googleapis/google-cloud-go/compare/speech-v1.12.1...speech/v1.13.0) (2023-01-26)


### Features

* **speech:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))
* **speech:** Added ABNF Grammars field in Speech Adaptation     * Added a new field to Speech Adaptation to specify ABNF grammar       definitions ([3115df4](https://github.com/googleapis/google-cloud-go/commit/3115df407cd4876d58c79e726308e9f229ceb6ed))
* **speech:** Added new fields to facilitate debugging * Added new field to Speech response proto, to give more information to indicate whether, or not, Biasing was applied (eg. did Biasing application timed out). * Added request_id to Speech response protos. ([bf75547](https://github.com/googleapis/google-cloud-go/commit/bf75547278ef342c79b958e886925da553b0bcc2))
* **speech:** Rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))
* **speech:** Rewrite signatures in terms of new types for betas ([9f303f9](https://github.com/googleapis/google-cloud-go/commit/9f303f9efc2e919a9a6bd828f3cdb1fcb3b8b390))
* **speech:** Start generating apiv2 ([#6891](https://github.com/googleapis/google-cloud-go/issues/6891)) ([1c7e02f](https://github.com/googleapis/google-cloud-go/commit/1c7e02f6871d3fbd5475a549405ba5b94fd28100))
* **speech:** Start generating proto message types ([563f546](https://github.com/googleapis/google-cloud-go/commit/563f546262e68102644db64134d1071fc8caa383))
* **speech:** Start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))


### Documentation

* **speech:** Clarify boost usage in Reference ([2359f92](https://github.com/googleapis/google-cloud-go/commit/2359f92ed3109415a3aed8d1feb15d1f360f3cd7))

## [1.12.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.12.0...speech/v1.12.1) (2023-01-26)


### Documentation

* **speech:** Clarify boost usage in Reference ([2359f92](https://github.com/googleapis/google-cloud-go/commit/2359f92ed3109415a3aed8d1feb15d1f360f3cd7))

## [1.12.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.11.0...speech/v1.12.0) (2023-01-10)


### Features

* **speech:** Added ABNF Grammars field in Speech Adaptation     * Added a new field to Speech Adaptation to specify ABNF grammar       definitions ([3115df4](https://github.com/googleapis/google-cloud-go/commit/3115df407cd4876d58c79e726308e9f229ceb6ed))

## [1.11.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.10.0...speech/v1.11.0) (2023-01-04)


### Features

* **speech:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))

## [1.10.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.9.0...speech/v1.10.0) (2022-12-15)


### Features

* **speech:** Added new fields to facilitate debugging * Added new field to Speech response proto, to give more information to indicate whether, or not, Biasing was applied (eg. did Biasing application timed out). * Added request_id to Speech response protos. ([bf75547](https://github.com/googleapis/google-cloud-go/commit/bf75547278ef342c79b958e886925da553b0bcc2))

## [1.9.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.8.0...speech/v1.9.0) (2022-11-03)


### Features

* **speech:** rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))

## [1.8.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.7.0...speech/v1.8.0) (2022-10-25)


### Features

* **speech:** Start generating apiv2 ([#6891](https://github.com/googleapis/google-cloud-go/issues/6891)) ([1c7e02f](https://github.com/googleapis/google-cloud-go/commit/1c7e02f6871d3fbd5475a549405ba5b94fd28100))
* **speech:** start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))

## [1.7.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.6.0...speech/v1.7.0) (2022-09-21)


### Features

* **speech:** rewrite signatures in terms of new types for betas ([9f303f9](https://github.com/googleapis/google-cloud-go/commit/9f303f9efc2e919a9a6bd828f3cdb1fcb3b8b390))

## [1.6.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.5.0...speech/v1.6.0) (2022-09-19)


### Features

* **speech:** start generating proto message types ([563f546](https://github.com/googleapis/google-cloud-go/commit/563f546262e68102644db64134d1071fc8caa383))

## [1.5.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.4.0...speech/v1.5.0) (2022-06-29)


### Features

* **speech:** start generating REST client for beta clients ([25b7775](https://github.com/googleapis/google-cloud-go/commit/25b77757c1e6f372e03bf99ab7461264bba48d26))

## [1.4.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.3.1...speech/v1.4.0) (2022-05-24)


### Features

* **speech:** Add adaptation proto for v1 api ([6ef576e](https://github.com/googleapis/google-cloud-go/commit/6ef576e2d821d079e7b940cd5d49fe3ca64a7ba2))

### [1.3.1](https://github.com/googleapis/google-cloud-go/compare/speech/v1.3.0...speech/v1.3.1) (2022-04-14)


### Bug Fixes

* **speech:** use full link in comment to fix JSDoc broken link ([19a9ef2](https://github.com/googleapis/google-cloud-go/commit/19a9ef2d9b8d77d3bc3e4c11c7f1f3e47700edd4))

## [1.3.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.2.0...speech/v1.3.0) (2022-02-23)


### Features

* **speech:** set versionClient to module version ([55f0d92](https://github.com/googleapis/google-cloud-go/commit/55f0d92bf112f14b024b4ab0076c9875a17423c9))

## [1.2.0](https://github.com/googleapis/google-cloud-go/compare/speech/v1.1.0...speech/v1.2.0) (2022-02-14)


### Features

* **speech:** add file for tracking version ([17b36ea](https://github.com/googleapis/google-cloud-go/commit/17b36ead42a96b1a01105122074e65164357519e))

## [1.1.0](https://www.github.com/googleapis/google-cloud-go/compare/speech/v1.0.0...speech/v1.1.0) (2022-01-04)


### Features

* **speech:** add result_end_time to SpeechRecognitionResult ([a2c0bef](https://www.github.com/googleapis/google-cloud-go/commit/a2c0bef551489c9f1d0d12b973d3bf095354841e))
* **speech:** added alternative_language_codes to RecognitionConfig feat: WEBM_OPUS codec feat: SpeechAdaptation configuration feat: word confidence feat: spoken punctuation and spoken emojis feat: hint boost in SpeechContext ([a2c0bef](https://www.github.com/googleapis/google-cloud-go/commit/a2c0bef551489c9f1d0d12b973d3bf095354841e))

## 1.0.0

Stabilize GA surface.

## [0.2.0](https://www.github.com/googleapis/google-cloud-go/compare/speech/v0.1.0...speech/v0.2.0) (2021-08-30)


### Features

* **speech:** Add transcript normalization ([b31646d](https://www.github.com/googleapis/google-cloud-go/commit/b31646d1e12037731df4b5c0ba9f60b6434d7b9b))

## v0.1.0

This is the first tag to carve out speech as its own module. See
[Add a module to a multi-module repository](https://github.com/golang/go/wiki/Modules#is-it-possible-to-add-a-module-to-a-multi-module-repository).
