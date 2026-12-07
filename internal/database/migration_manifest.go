package database

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrMigrationIntegrity means the embedded SQL inventory differs from the
// reviewed publication manifest. It does not describe a database history hash.
var ErrMigrationIntegrity = errors.New("embedded migrations differ from the published manifest")

type publishedMigration struct {
	version int64
	name    string
	sha256  string
}

// Entries 1-28 come from the published schema-28 PostgreSQL-17 catalog. Entry 29
// appends the reviewed user-deletion SQL; its live catalog export is separate.
// Digests are never regenerated from the SQL being checked. Published entries
// are immutable; a new migration requires a reviewed manifest append.
// Existing schema_migrations rows contain no execution digest, so this manifest
// checks this release's SQL bytes without inventing historical evidence.
var publishedMigrations = [...]publishedMigration{
	{1, "0001_identity.sql", "ff241911dd14187a8195729d3b8e770ffb1daf77b06dafaf8d4d66cbab7cf0e4"},
	{2, "0002_library.sql", "ea0f3207ab54b782d372fffd44a01a261efe49ce1a6ec33e2946eda4cd52f85d"},
	{3, "0003_local_metadata.sql", "6b70754ae06d5242e2655dd607be298c53c70723a90a43571d31922fac7a5749"},
	{4, "0004_catalog_entities.sql", "f9585f2308b3866732a0869780827e7f2f26ebe5be4aafeb31fc051c508a0ea9"},
	{5, "0005_item_images.sql", "36c877e09547472b5a7a76db6877c080e4ede07286e859c574d3c2c1f77f9dbb"},
	{6, "0006_playback_state.sql", "3367f4a9c729d1b9ac64fff49f7ff94bf15be7f4bc4faf0e1f6d12e4bab2bdbd"},
	{7, "0007_client_capabilities.sql", "9419a7650a855b1d66b3b4e7a12d7767002bbd24245c1773e0d4c8737efcfe4b"},
	{8, "0008_player_state.sql", "e9eccfc1337e31a7d0d29b9aa172e107a8c27ecd231f17b05e9b6c3da18ea020"},
	{9, "0009_subtitles.sql", "4715d8b876667c3add834b763cf40c307be757847baf65e8456226a28dcee2ff"},
	{10, "0010_encoding_jobs.sql", "89350f4af91ec3faf6f64baf9fb2d0eb04f105e118d9349829dfb3063973b9a2"},
	{11, "0011_encoding_vod_plans.sql", "28528a186744bd1764cc8e0e8cf00ab3d780e77d66832a529ee7776b50b92970"},
	{12, "0012_client_playback_references.sql", "78fb1d6b2103e294c66cda61a50e7380c088066814b5c29312080f0d263c81e6"},
	{13, "0013_managed_users.sql", "48b9e8cb4be24fccf7e18b5e4e545ca9bb38dba35e46dd70bf7f129cff6fd733"},
	{14, "0014_item_metadata.sql", "645f08272ef8798774abf29cc763c37ea495dde180becfc4430e985a02cd164a"},
	{15, "0015_scan_force_probe.sql", "7e0fd4bc4ddd9a6f7d4816037f04858b1f94d731a9f6fd1035b604a815280d49"},
	{16, "0016_application_keys.sql", "6ad83dc395088262b083842624903cf78603a62fb269038b1dc5e98cdc3cb586"},
	{17, "0017_devices.sql", "5e8bff2674c99e5ac9112b3d8b8cdc950c613bf5e3e494030acc3d8fa31e5bb4"},
	{18, "0018_application_key_devices.sql", "d49056b88b9492e6ec5df772a1ca058bc1e4e7f9fdcae5c86797b07f532dc48e"},
	{19, "0019_scheduled_tasks.sql", "f9e09f2f565db518b5587556e17c6bd070e95e6b615d11faf708fc432f2740fd"},
	{20, "0020_managed_settings.sql", "143510429253806856d5e939a70cb0aea0c539b6f3d52efd8ce7f798d081776f"},
	{21, "0021_configuration_compatibility.sql", "345d6da03088e3a9f769ea26f6d65f717f2d7ca415b2cbf3aac40d2f5e279265"},
	{22, "0022_activity_entries.sql", "b1adcfb3a51d2911dc586eec678beb9940b140938382abf764615064441aa9dd"},
	{23, "0023_backup_activity.sql", "e45fba3a0b447a1df2bcef063d7eab0257096b227000dbf94bf9c8871aa01923"},
	{24, "0024_user_settings.sql", "2a9c159f111073a1c01bbbda158cfe3d98d25f417d70c7eda14b70a7798a3972"},
	{25, "0025_music_artists.sql", "3b21cac79173b4b9184d73b76066aff4199a4d6d4ad6fc64d2d0d826796b6eaf"},
	{26, "0026_theme_owners.sql", "c4b7485174fe655524fe5de6973f9d75a6ce7917f4ebd82476ac1c13be5817e8"},
	{27, "0027_movie_extras.sql", "b62d0422dddb9e258f46589898f672b08fc6e4c12fea7456059f855a6600353c"},
	{28, "0028_storage_root_bindings.sql", "85eab266e6c7f13c34370e562a45e53ad4bdce148ff8d24c428f8ebd1505ddb0"},
	{29, "0029_user_deletion_activity.sql", "cc2bc10bdd78866854559485b05c34018b4d6ea2ec9e25c880ff234609388564"},
	{30, "0030_playlists_collections.sql", "2a87384ef8eef2425dd13d75468f8ceb2b49be043be1bb9af282c6d74743fae6"},
	{31, "0031_online_providers.sql", "751d206d5a55104b8fdc83d900fa1e18e680f0e8fe02ee308c0cad9ec13b4b64"},
	{32, "0032_management_extensions.sql", "1ffe2ef8fb7810bcbda4641e8813b77225e0130e102ef53cfbac21c05cf1fbb3"},
	{33, "0033_subtitle_styles.sql", "ab04a075a70d501e5cb11fdda8212666478f86c8a8d8fa2726d4fe5b24b36d5b"},
	{34, "0034_media_deletion_operations.sql", "6553630d31803d351859e0ad60811059b8ddc4f53914cb3de532637405c657cd"},
	{35, "0035_dynamic_playback.sql", "a69e32ca488467d69f26d5dd688525b48896c683c9b9bb42a26a0ae24910e67a"},
	{36, "0036_library_editing.sql", "648fef528ec0ca156ab5bd56efb4d6401a5fdb9e3973f16eb589f9d136bca716"},
	{37, "0037_user_preferences.sql", "f07125bce70286ffb9cbc854ad9fbca518dbf3fd42fd5dabffb631a8f40789ef"},
	{38, "0038_artwork_entity_state.sql", "8a4379545b8cc0c3b7720a82c8455673a3d6fb1fe43daa30afe4f29a055ddb84"},
	{39, "0039_music_metadata.sql", "c05fa509d6966c4bddae7d432c7ccfe7d9e14bb755d6e4a3f1ff249fbd500a09"},
	{40, "0040_management_events.sql", "b79c5bbdf0244c8124eb14fb7679ce94bc2d5c4ca9d01acad9bc049ee69f2ac0"},
	{41, "0041_music_activity.sql", "e6bd647e9d45a3c8ce79bf94123fdd7f91abcf7a89157677868e2da09e8ed6e5"},
	{42, "0042_local_credentials.sql", "7286b64e80458df90b77d8b695744506eef13e12b57cef6cb16eb520355fbf95"},
	{43, "0043_intro_markers.sql", "a59e9d9fc44ffbbe4b727d2a86b6508138dcc9ec68aa4bdda74ec3be57476d78"},
	{44, "0044_media_operations.sql", "d579e1699c2cc1c263cd02b671bb3df28368071c0d34db771526ea06a8895453"},
	{45, "0045_embedded_artwork.sql", "d4406391ac884dac31eef84b75b4f4cb73390b29f162b31821a55765dba6ca5c"},
	{46, "0046_expected_episodes.sql", "1b1336f5c43dedd3969a1ca0bd86df6acab0c9b2b2715513cd9987c6ebdce838"},
	{47, "0047_managed_execution_settings.sql", "33863c8d0d095b76772d40cb982791643242725b1d55d5b8cb7eb0042fed4365"},
	{48, "0048_notifications.sql", "f2e67f5e47e61634c4f407d417a0e54464ad1294da932c2ffbc34b439bcd558c"},
	{49, "0049_sorting_and_tv_audit.sql", "fc32b3a69ab5d90dc9b6073714007d9de0376d9e5cac9cdf061469da740b03e3"},
	{50, "0050_media_analysis.sql", "2142a6038c6a12199d15f6f1ba2a954e29b2680a55ae90b83a82100d9064b482"},
	{51, "0051_library_intro_automation.sql", "9e18bcbc59a9399a1a4193b934d0e64245bc3fa035b6a489ea118d91876c5045"},
	{52, "0052_library_preview_automation.sql", "1b7c44a2e1db57d31e012e6bc786909ac8215980dddce2176450a07d0cc561b8"},
	{53, "0053_analysis_refinement_cache.sql", "32b9855ed30f64989f914badb2a422a32f6c048a84b2bc53954e6600cf9f2f61"},
	{54, "0054_intro_skipper_options.sql", "6a522d73fbacbbe6949519e7f2fd73e50f7f95740659b1d5016a29e4b44aa27d"},
	{55, "0055_playback_demand_revision.sql", "8e2f2b3663e4af9b9c45fbfad7df7177630692a2c49d3f8983b2519b8a1e7809"},
	{56, "0056_credits_markers.sql", "bd28da2a4b24d12ed88816d5255dd7d4f134859260e28ca43695167f3d2a0d2a"},
	{57, "0057_background_previews.sql", "112eab5cd47fe8304bc57d3a6e9f377b0ea4a353911ef9dac642bee81b1fd88d"},
	{58, "0058_audio_waveforms.sql", "0a01ada175c880c217083ed104e6cedeca32169594a5cad016c3ca2b97885e9a"},
	{59, "0059_credits_analysis.sql", "41a31239de50aa859f95654750c3b1ee3ad402af1a12999e3e925ea77e59d9e7"},
	{60, "0060_subtitle_timelines.sql", "e8c704760274d884a37991275073bd639550bd785e80130a42646e0e6dde2251"},
	{61, "0061_external_bitmap_subtitles.sql", "e2e9821726b7cded5f147c5b5ff0c04ce84185ab40b903fb34dbeba1e961e0d3"},
	{62, "0062_notification_disabled_transport.sql", "24e77e24f632deca843082874bcb2b2d44ec4bb425356e8abdac463ca83bdad2"},
	{63, "0063_media_operation_source_revision.sql", "9fb1e687f863972e2c4fcc0cd77e98289b479b01444cd9c05b25e6f8a28b300b"},
	{64, "0064_item_reference_indexes.sql", "a65f8e5f2f53bda2ae356ecb17f0e7bf3bdf0ecaaf25cfa8510c263c4419a283"},
	{65, "0065_task_runs_completed_index.sql", "55236d310fdd36f6e6b6f4c54fd622f83892c386e28a22682837d3daab7202d1"},
	{66, "0066_linux_auxiliary_paths.sql", "4b18305673016f02358624e394e18a8a23981aec63a5dd789a774829ff20223e"},
	{67, "0067_media_operations_pending_index.sql", "796f54cff22c7544fbfa3e80123a6033eb49af6e707ad2b59cdf67c8211d46c0"},
	{68, "0068_catalog_entity_reuse.sql", "bf88f792671a305d4da05a1cf358af719e64de4e6fd209cac6f64e4713becacb"},
	{69, "0069_admin_notification_destinations.sql", "97abf41c704d3668896f5dbafd8a913b6afd8f1232406f3789951b191e440eb1"},
	{70, "0070_provider_configuration.sql", "8701c783c8f89038f496f1c80da13c2e92a6352833646e7981b5645e3970d1e6"},
	{71, "0071_backup_policy.sql", "2fd267c69e240b0375f6ba6c9f8f00e159c5161d2f16bd63b61353488f35ce76"},
	{72, "0072_server_policy.sql", "51cd2399cdc6e33d92d4c546643b1f52ce1685c6e5ee49769c58d7bb3884bbc0"},
	{73, "0073_series_display_order.sql", "c1d22a6ebbcc7f136403f165c2c5c1ff42809b17ad9d52feb1358d56560fb47f"},
	{74, "0074_user_activity.sql", "97e85a8339b9d64284944aff93bfba8f9536cd8f40f382fa4f3979576affa577"},
	{75, "0075_online_images.sql", "8646d89758b82f7bfa71d3a44bcb60ee51489a88c8ad81ff81b6cd2b2ffabf02"},
	{76, "0076_playback_activity.sql", "b8bf69455ca73ac07e188db78174707ba81ab2d2fdeffaf67429de05b73790df"},
	{77, "0077_managed_transcoding_options.sql", "6bc704aed4d6385da9dd821425fbc96c2660f7d312ce03f5d1421b560e6fbaa6"},
	{78, "0078_managed_transcoding_controls.sql", "352ac2837596565caf430b12530e5de29aa16df6eab4a8e814ae2a6f3078c67c"},
	{79, "0079_local_metadata_ingest.sql", "1e537597c663713c02176bade1f87d89aab33cc65a8f3acf126a73f7b86d23d4"},
	{80, "0080_dolby_vision_verification.sql", "72c5d258be1875d65f172061b3f6907f9a09a871e6a97488c04608589f46e8c4"},
	{81, "0081_local_nfo_recovery.sql", "f559dda9c66f09bb4fc3d76bff985627b39a9b897c2a531289d92f167d239568"},
	{82, "0082_seek_index_yield.sql", "cb4b8f83fdd8f4b2800f7a15077847a918e909871c70cc12d3ab04d460ff531a"},
	{83, "0083_scan_target_paths.sql", "716cba34a78d3583f4748f60370cf4ed108485ae17c466acb0249ee7b9ddd622"},
	{84, "0084_audio_timing_ingest.sql", "9fab2f98c2f4073a69b7835a2cb2a3bcc3865933ca355dfb110fe3d4a047a288"},
	{85, "0085_task_event_library_scopes.sql", "414bd961273b5932dbdc62291754f6dbe470401c15fa84e9ffba8fb7286426a5"},
	{86, "0086_managed_generated_hls_windows.sql", "09a5fd9754d481b1b4534b359bef13e82d1e4da02734d1571c8add306b9c6a5f"},
	{87, "0087_managed_playback_transcoding_switches.sql", "b821ad91a6bb47f8f9cf2eeb47875399145781df49e826ebf497a08232441c3d"},
	{88, "0088_managed_video_audio_transcoding_switches.sql", "e48beb96b067283886f50e071ed616c12741d45b01135de1f4761204bc585f45"},
	{89, "0089_notification_userdata_per_user_lock.sql", "66d376a8c691bcc509c6000cf0b75578ea0c40d0244197d420c46c3c0cd74330"},
	{90, "0090_hot_query_and_task_indexes.sql", "1d5d00f3d1ad2de1e4963afaa58394fb44d6eb1be97ac670714c0d33557117f6"},
	{91, "0091_local_metadata_ingest_backoff.sql", "2c0f025467c9995734c347cf7ab5a3406d7c82595d8ed93150268eca8eefb0c6"},
	{92, "0092_detached_subtitles.sql", "e5c89ec013317bd5e1926b4f9e80030e196cbf264a95f7bb3b2b05094c90ba68"},
	{93, "0093_managed_metadata_and_host_status.sql", "1687b28a7f9cd69beecaa0e4d1124844d7acd76adfb08ae57d720751fb3b3da2"},
	{94, "0094_search_hints_ngram_indexes.sql", "f7e3f7578427363d611ef774eb943e3073ac7fd49fbc7b67c655ae23ad8b305f"},
	{95, "0095_runtime_invalidation_epochs.sql", "54f4a2f5203665d84b5176a5e2a3fa69f8e40b552b7dc1f8ac1035f006637d67"},
	{96, "0096_statement_item_triggers.sql", "216732f64e68cb295763e869325d2dbadabcb2e9b85f660dde3b24a429c341cd"},
	{97, "0097_artwork_entity_catalog_epoch.sql", "da6a44a46e2ba559d60bc5f4bc8beb1f996738dba897f35910a7d7c93954912f"},
}

func validatePublishedMigrations(available []migration) error {
	if len(available) != len(publishedMigrations) {
		return fmt.Errorf("%w: unexpected SQL inventory", ErrMigrationIntegrity)
	}
	for index, expected := range publishedMigrations {
		item := available[index]
		if expected.version != int64(index+1) || item.version != expected.version || item.name != expected.name {
			return fmt.Errorf("%w: unexpected migration at version %d", ErrMigrationIntegrity, expected.version)
		}
		digest := sha256.Sum256([]byte(item.sql))
		if hex.EncodeToString(digest[:]) != expected.sha256 {
			return fmt.Errorf("%w: checksum mismatch at version %d", ErrMigrationIntegrity, expected.version)
		}
		available[index].sha256 = expected.sha256
	}
	return nil
}
