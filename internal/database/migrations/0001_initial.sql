--
-- PostgreSQL database dump
--


-- Dumped from database version 17.12
-- Dumped by pg_dump version 17.12


--
-- Name: advance_library_edit_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION advance_library_edit_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        UPDATE libraries SET revision = revision + 1 WHERE id = OLD.library_id;
        RETURN OLD;
    END IF;
    UPDATE libraries SET revision = revision + 1 WHERE id = NEW.library_id;
    IF TG_OP = 'UPDATE' AND OLD.library_id <> NEW.library_id THEN
        UPDATE libraries SET revision = revision + 1 WHERE id = OLD.library_id;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: assign_theme_owner_id(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION assign_theme_owner_id() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Bind to the inserting item's schema rather than a caller search path.
    EXECUTE pg_catalog.format(
        'INSERT INTO %I.theme_owner_ids (item_id) SELECT id FROM new_items ORDER BY id',
        TG_TABLE_SCHEMA
    );
    RETURN NULL;
END;
$$;


--
-- Name: catalog_metadata_automatic_values(text, text, text, text, integer, integer, jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION catalog_metadata_automatic_values(p_name text, p_sort_name text, p_overview text, p_type text, p_index integer, p_parent_index integer, p_source jsonb) RETURNS jsonb
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT source || jsonb_build_object(
        'Name', p_name, 'SortName', p_sort_name, 'Overview', p_overview,
        'OriginalTitle', COALESCE(source->>'OriginalTitle', ''),
        'OfficialRating', COALESCE(source->>'OfficialRating', ''),
        'ProductionYear', source->'ProductionYear',
        'PremiereDate', source->'PremiereDate',
        'CommunityRating', source->'CommunityRating',
        'ProviderIDs', CASE WHEN jsonb_typeof(source->'ProviderIDs') = 'object' THEN source->'ProviderIDs' ELSE '{}'::jsonb END,
        'Genres', CASE WHEN jsonb_typeof(source->'Genres') = 'array' THEN source->'Genres' ELSE '[]'::jsonb END,
        'Tags', CASE WHEN jsonb_typeof(source->'Tags') = 'array' THEN source->'Tags' ELSE '[]'::jsonb END,
        'Studios', CASE WHEN jsonb_typeof(source->'Studios') = 'array' THEN source->'Studios' ELSE '[]'::jsonb END,
        'People', CASE WHEN jsonb_typeof(source->'People') = 'array' THEN source->'People' ELSE '[]'::jsonb END,
        'IndexNumber', CASE WHEN p_type IN ('Season', 'Episode') THEN p_index
            WHEN p_type = 'Audio' THEN CASE WHEN source ? 'IndexNumber' THEN
                CASE WHEN jsonb_typeof(source->'IndexNumber') = 'number' THEN
                    CASE WHEN (source->>'IndexNumber')::numeric BETWEEN 0 AND 2147483647
                        AND trunc((source->>'IndexNumber')::numeric) = (source->>'IndexNumber')::numeric
                        THEN ((source->>'IndexNumber')::numeric)::integer END
                END ELSE NULLIF(p_index, 0) END END,
        'ParentIndexNumber', CASE WHEN p_type = 'Episode' THEN p_parent_index
            WHEN p_type = 'Audio' THEN CASE WHEN source ? 'ParentIndexNumber' THEN
                CASE WHEN jsonb_typeof(source->'ParentIndexNumber') = 'number' THEN
                    CASE WHEN (source->>'ParentIndexNumber')::numeric BETWEEN 0 AND 2147483647
                        AND trunc((source->>'ParentIndexNumber')::numeric) = (source->>'ParentIndexNumber')::numeric
                        THEN ((source->>'ParentIndexNumber')::numeric)::integer END
                END ELSE NULLIF(p_parent_index, 0) END END)
    FROM (SELECT CASE WHEN jsonb_typeof(p_source) = 'object' THEN p_source ELSE '{}'::jsonb END AS source) normalized;
$$;




--
-- Name: items; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE items (
    id text NOT NULL,
    library_id text NOT NULL,
    root_id text,
    parent_id text,
    name text NOT NULL,
    sort_name text NOT NULL,
    type text NOT NULL,
    path text DEFAULT ''::text NOT NULL,
    relative_path text DEFAULT ''::text NOT NULL,
    overview text DEFAULT ''::text NOT NULL,
    is_folder boolean DEFAULT false NOT NULL,
    index_number integer DEFAULT 0 NOT NULL,
    parent_index_number integer DEFAULT 0 NOT NULL,
    media jsonb,
    file_identity text DEFAULT ''::text NOT NULL,
    file_size bigint DEFAULT 0 NOT NULL,
    modified_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    local_metadata jsonb,
    local_metadata_hash text DEFAULT ''::text NOT NULL,
    local_metadata_path text DEFAULT ''::text NOT NULL,
    media_operation_source_revision text,
    media_operation_source_binding_revision bigint,
    CONSTRAINT items_local_metadata_hash_format CHECK (((local_metadata_hash = ''::text) OR (local_metadata_hash ~ '^[0-9a-f]{64}$'::text)))
);


--
-- Name: catalog_metadata_source_key(items); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION catalog_metadata_source_key(p_item items) RETURNS jsonb
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT jsonb_build_object('Hash', p_item.local_metadata_hash, 'NFOPath', p_item.local_metadata_path,
        'Type', p_item.type, 'IsFolder', p_item.is_folder, 'ParentId', p_item.parent_id,
        'Path', p_item.path, 'RootId', p_item.root_id, 'RelativePath', p_item.relative_path,
        'HasNFO', p_item.local_metadata IS NOT NULL);
$$;


--
-- Name: delete_owned_media_collection_items(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION delete_owned_media_collection_items() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    UPDATE items SET parent_id = NULL, updated_at = clock_timestamp()
    WHERE parent_id IN (SELECT item_id FROM media_collections WHERE owner_id = OLD.id)
      AND id NOT IN (SELECT item_id FROM media_collections WHERE owner_id = OLD.id);
    DELETE FROM items WHERE id IN (
        SELECT item_id FROM media_collections WHERE owner_id = OLD.id
    );
    RETURN OLD;
END;
$$;


--
-- Name: enforce_task_analysis_scope_key(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION enforce_task_analysis_scope_key() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE analysis boolean;
BEGIN
 SELECT task_key IN ('media.intro_analysis','media.preview_generation','media.credits_analysis') INTO STRICT analysis FROM task_runs WHERE id=NEW.run_id;
 IF analysis <> (NEW.analysis_scope_key<>'') THEN RAISE EXCEPTION 'task analysis scope key mismatch'; END IF;
 RETURN NEW;
END $$;


--
-- Name: goby_bump_auth_epoch(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_bump_auth_epoch() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_auth_epoch_seq');
    RETURN NULL;
END
$$;


--
-- Name: goby_bump_auth_epoch_on_play_expiry_shrink(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_bump_auth_epoch_on_play_expiry_shrink() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.expires_at IS DISTINCT FROM OLD.expires_at AND (NEW.expires_at IS NULL OR OLD.expires_at IS NULL OR NEW.expires_at < OLD.expires_at) THEN
        PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_auth_epoch_seq');
    END IF;
    RETURN NULL;
END
$$;


--
-- Name: goby_bump_catalog_epoch(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_bump_catalog_epoch() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_catalog_epoch_seq');
    RETURN NULL;
END
$$;


--
-- Name: goby_generated_sort_name(text, text[], boolean); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_generated_sort_name(name text, words text[], preserve_case boolean DEFAULT false) RETURNS text
    LANGUAGE plpgsql IMMUTABLE
    AS $$
DECLARE original text := CASE WHEN preserve_case THEN COALESCE(name,'') ELSE goby_sort_fold(COALESCE(name,'')) END;
        candidate text;
        word text;
        remaining text;
        whitespace text := U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000';
BEGIN
    candidate := btrim(original,whitespace);
    FOREACH word IN ARRAY words LOOP
        IF goby_sort_fold(left(candidate,char_length(word)))=goby_sort_fold(word)
           AND char_length(candidate)>char_length(word)
           AND strpos(whitespace,substr(candidate,char_length(word)+1,1))>0 THEN
            remaining := btrim(substr(candidate,char_length(word)+1),whitespace);
            IF remaining<>'' THEN RETURN remaining; END IF;
        END IF;
    END LOOP;
    RETURN original;
END $$;


--
-- Name: goby_queue_admin_activity_notification(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_queue_admin_activity_notification() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    destination record;
    event_type text;
    event_title text;
    delivery_id text;
    queued integer;
BEGIN
    event_type := CASE
        WHEN NEW.action IN ('user.created','user.updated','user.deleted','user.password_reset') THEN 'UserChanges'
        WHEN NEW.action = 'session.login' THEN 'SignIn'
        WHEN NEW.action IN ('library.created','library.updated','library.removed','library.root_binding.updated') THEN 'LibraryChanges'
        WHEN NEW.action = 'scan.finished' THEN 'ScanFinished'
        WHEN NEW.action = 'task.finished' THEN 'TaskFinished'
        WHEN NEW.action = 'backup.published' AND NEW.state = 'completed' THEN 'BackupFinished'
        WHEN NEW.action = 'metadata.updated' THEN 'MetadataChanges'
        ELSE '' END;
    IF event_type = '' THEN RETURN NEW; END IF;
    event_title := CASE event_type
        WHEN 'UserChanges' THEN 'User account changed'
        WHEN 'SignIn' THEN 'User signed in'
        WHEN 'LibraryChanges' THEN 'Media library changed'
        WHEN 'ScanFinished' THEN 'Library scan finished'
        WHEN 'TaskFinished' THEN 'Scheduled task finished'
        WHEN 'BackupFinished' THEN 'Backup published'
        ELSE 'Metadata changed' END;
    FOR destination IN SELECT d.id,d.revision FROM admin_notification_destinations d
        JOIN users u ON u.id=d.owner_user_id
        WHERE d.enabled AND event_type=ANY(d.event_ids) AND u.is_administrator AND NOT u.is_disabled
        ORDER BY d.id FOR UPDATE OF d LOOP
        SELECT count(*) INTO queued FROM admin_notification_deliveries
            WHERE destination_id=destination.id AND state IN ('pending','sending');
        IF queued >= 256 THEN
            UPDATE admin_notification_destinations SET dropped_count=LEAST(dropped_count::bigint+1,2147483647),last_outcome='queue_capacity'
                WHERE id=destination.id;
            CONTINUE;
        END IF;
        delivery_id := md5(destination.id || ':activity:' || NEW.id::text);
        INSERT INTO admin_notification_deliveries(id,destination_id,destination_revision,source_key,event_kind,payload)
        VALUES(delivery_id,destination.id,destination.revision,'activity:' || NEW.id::text,event_type,
            jsonb_build_object('EventId',delivery_id,'Kind',event_type,'Title',event_title,
                'Summary',NEW.action || ' · ' || NEW.resource_kind || ' ' || NEW.resource_id
                    || CASE WHEN NEW.state <> '' THEN ' · ' || NEW.state ELSE '' END,
                'OccurredAt',NEW.created_at)) ON CONFLICT(destination_id,source_key) DO NOTHING;
    END LOOP;
    RETURN NEW;
END $$;




--
-- Name: goby_record_notification_source(text, text, text, jsonb, boolean, boolean); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_record_notification_source(p_id text, p_kind text, p_user text, p_refs jsonb, p_recursive boolean, p_resync boolean) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE next_sequence bigint;
BEGIN
    PERFORM id FROM notification_transport WHERE id=1 FOR SHARE;
    IF NOT EXISTS(SELECT 1 FROM notification_transport WHERE id=1 AND enabled) THEN RETURN; END IF;
    IF p_user IS NOT NULL THEN
        PERFORM pg_advisory_xact_lock_shared(1735352916, hashtext(p_user));
        IF NOT EXISTS(SELECT 1 FROM notification_registrations r JOIN sessions s ON s.id=r.session_id JOIN users u ON u.id=r.user_id
             WHERE r.enabled AND r.user_id=p_user AND s.kind='emby' AND s.user_id=r.user_id AND s.revoked_at IS NULL AND s.expires_at>clock_timestamp()
             AND NOT u.is_disabled AND p_kind=ANY(r.event_ids)) THEN RETURN; END IF;
        PERFORM id FROM notification_journal_state WHERE id=1 FOR UPDATE;
    ELSE
        PERFORM id FROM notification_journal_state WHERE id=1 FOR UPDATE;
        IF NOT EXISTS(SELECT 1 FROM notification_registrations r JOIN sessions s ON s.id=r.session_id JOIN users u ON u.id=r.user_id
             WHERE r.enabled AND s.kind='emby' AND s.user_id=r.user_id AND s.revoked_at IS NULL AND s.expires_at>clock_timestamp()
             AND NOT u.is_disabled AND p_kind=ANY(r.event_ids)) THEN RETURN; END IF;
    END IF;
    IF p_kind='CatalogInvalidated' AND p_resync AND jsonb_array_length(p_refs)=0 THEN
        RAISE EXCEPTION USING ERRCODE='P0001',MESSAGE='notification_source_scope_required';
    END IF;
    DELETE FROM notification_source_events WHERE sequence <= COALESCE((SELECT min(source_cursor) FROM notification_registrations WHERE enabled),9223372036854775807);
    IF octet_length(p_refs::text)>524288 OR jsonb_array_length(p_refs)>4096 OR
       (NOT EXISTS(SELECT 1 FROM notification_source_events WHERE id=p_id) AND (SELECT count(*) FROM notification_source_events)>=512) OR
        (SELECT COALESCE(sum(octet_length(refs::text)),0) FROM notification_source_events WHERE id<>p_id)+octet_length(p_refs::text)>4194304 THEN
        RAISE EXCEPTION USING ERRCODE='P0001',MESSAGE='notification_source_capacity';
    END IF;
    UPDATE notification_journal_state SET sequence=sequence+1 WHERE id=1 RETURNING sequence INTO next_sequence;
    INSERT INTO notification_source_events(id,sequence,kind,user_id,refs,recursive,resync)
    VALUES(p_id,next_sequence,p_kind,p_user,p_refs,p_recursive,p_resync)
    ON CONFLICT(id) DO UPDATE SET sequence=EXCLUDED.sequence,refs=EXCLUDED.refs,recursive=EXCLUDED.recursive,resync=EXCLUDED.resync;
END $$;


--
-- Name: goby_search_grams(text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_search_grams(input text) RETURNS text[]
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
    SELECT COALESCE(
        ARRAY(
            SELECT DISTINCT substr(lower(input), pos, 2)
            FROM generate_series(1, GREATEST(char_length(lower(input)) - 1, 0)) AS pos
        ),
        ARRAY[]::text[]
    )
$$;


--
-- Name: goby_sort_fold(text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_sort_fold(value text) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT CASE
        WHEN octet_length(COALESCE(value,'')) = char_length(COALESCE(value,''))
        THEN translate(COALESCE(value,''),'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz')
        ELSE translate(COALESCE(value,''),U&'\0041\0042\0043\0044\0045\0046\0047\0048\0049\004A\004B\004C\004D\004E\004F\0050\0051\0052\0053\0054\0055\0056\0057\0058\0059\005A\00C0\00C1\00C2\00C3\00C4\00C5\00C6\00C7\00C8\00C9\00CA\00CB\00CC\00CD\00CE\00CF\00D0\00D1\00D2\00D3\00D4\00D5\00D6\00D8\00D9\00DA\00DB\00DC\00DD\00DE\0100\0102\0104\0106\0108\010A\010C\010E\0110\0112\0114\0116\0118\011A\011C\011E\0120\0122\0124\0126\0128\012A\012C\012E\0130\0132\0134\0136\0139\013B\013D\013F\0141\0143\0145\0147\014A\014C\014E\0150\0152\0154\0156\0158\015A\015C\015E\0160\0162\0164\0166\0168\016A\016C\016E\0170\0172\0174\0176\0178\0179\017B\017D\0181\0182\0184\0186\0187\0189\018A\018B\018E\018F\0190\0191\0193\0194\0196\0197\0198\019C\019D\019F\01A0\01A2\01A4\01A6\01A7\01A9\01AC\01AE\01AF\01B1\01B2\01B3\01B5\01B7\01B8\01BC\01C4\01C5\01C7\01C8\01CA\01CB\01CD\01CF\01D1\01D3\01D5\01D7\01D9\01DB\01DE\01E0\01E2\01E4\01E6\01E8\01EA\01EC\01EE\01F1\01F2\01F4\01F6\01F7\01F8\01FA\01FC\01FE\0200\0202\0204\0206\0208\020A\020C\020E\0210\0212\0214\0216\0218\021A\021C\021E\0220\0222\0224\0226\0228\022A\022C\022E\0230\0232\023A\023B\023D\023E\0241\0243\0244\0245\0246\0248\024A\024C\024E\0370\0372\0376\037F\0386\0388\0389\038A\038C\038E\038F\0391\0392\0393\0394\0395\0396\0397\0398\0399\039A\039B\039C\039D\039E\039F\03A0\03A1\03A3\03A4\03A5\03A6\03A7\03A8\03A9\03AA\03AB\03CF\03D8\03DA\03DC\03DE\03E0\03E2\03E4\03E6\03E8\03EA\03EC\03EE\03F4\03F7\03F9\03FA\03FD\03FE\03FF\0400\0401\0402\0403\0404\0405\0406\0407\0408\0409\040A\040B\040C\040D\040E\040F\0410\0411\0412\0413\0414\0415\0416\0417\0418\0419\041A\041B\041C\041D\041E\041F\0420\0421\0422\0423\0424\0425\0426\0427\0428\0429\042A\042B\042C\042D\042E\042F\0460\0462\0464\0466\0468\046A\046C\046E\0470\0472\0474\0476\0478\047A\047C\047E\0480\048A\048C\048E\0490\0492\0494\0496\0498\049A\049C\049E\04A0\04A2\04A4\04A6\04A8\04AA\04AC\04AE\04B0\04B2\04B4\04B6\04B8\04BA\04BC\04BE\04C0\04C1\04C3\04C5\04C7\04C9\04CB\04CD\04D0\04D2\04D4\04D6\04D8\04DA\04DC\04DE\04E0\04E2\04E4\04E6\04E8\04EA\04EC\04EE\04F0\04F2\04F4\04F6\04F8\04FA\04FC\04FE\0500\0502\0504\0506\0508\050A\050C\050E\0510\0512\0514\0516\0518\051A\051C\051E\0520\0522\0524\0526\0528\052A\052C\052E\0531\0532\0533\0534\0535\0536\0537\0538\0539\053A\053B\053C\053D\053E\053F\0540\0541\0542\0543\0544\0545\0546\0547\0548\0549\054A\054B\054C\054D\054E\054F\0550\0551\0552\0553\0554\0555\0556\10A0\10A1\10A2\10A3\10A4\10A5\10A6\10A7\10A8\10A9\10AA\10AB\10AC\10AD\10AE\10AF\10B0\10B1\10B2\10B3\10B4\10B5\10B6\10B7\10B8\10B9\10BA\10BB\10BC\10BD\10BE\10BF\10C0\10C1\10C2\10C3\10C4\10C5\10C7\10CD\13A0\13A1\13A2\13A3\13A4\13A5\13A6\13A7\13A8\13A9\13AA\13AB\13AC\13AD\13AE\13AF\13B0\13B1\13B2\13B3\13B4\13B5\13B6\13B7\13B8\13B9\13BA\13BB\13BC\13BD\13BE\13BF\13C0\13C1\13C2\13C3\13C4\13C5\13C6\13C7\13C8\13C9\13CA\13CB\13CC\13CD\13CE\13CF\13D0\13D1\13D2\13D3\13D4\13D5\13D6\13D7\13D8\13D9\13DA\13DB\13DC\13DD\13DE\13DF\13E0\13E1\13E2\13E3\13E4\13E5\13E6\13E7\13E8\13E9\13EA\13EB\13EC\13ED\13EE\13EF\13F0\13F1\13F2\13F3\13F4\13F5\1C89\1C90\1C91\1C92\1C93\1C94\1C95\1C96\1C97\1C98\1C99\1C9A\1C9B\1C9C\1C9D\1C9E\1C9F\1CA0\1CA1\1CA2\1CA3\1CA4\1CA5\1CA6\1CA7\1CA8\1CA9\1CAA\1CAB\1CAC\1CAD\1CAE\1CAF\1CB0\1CB1\1CB2\1CB3\1CB4\1CB5\1CB6\1CB7\1CB8\1CB9\1CBA\1CBD\1CBE\1CBF\1E00\1E02\1E04\1E06\1E08\1E0A\1E0C\1E0E\1E10\1E12\1E14\1E16\1E18\1E1A\1E1C\1E1E\1E20\1E22\1E24\1E26\1E28\1E2A\1E2C\1E2E\1E30\1E32\1E34\1E36\1E38\1E3A\1E3C\1E3E\1E40\1E42\1E44\1E46\1E48\1E4A\1E4C\1E4E\1E50\1E52\1E54\1E56\1E58\1E5A\1E5C\1E5E\1E60\1E62\1E64\1E66\1E68\1E6A\1E6C\1E6E\1E70\1E72\1E74\1E76\1E78\1E7A\1E7C\1E7E\1E80\1E82\1E84\1E86\1E88\1E8A\1E8C\1E8E\1E90\1E92\1E94\1E9E\1EA0\1EA2\1EA4\1EA6\1EA8\1EAA\1EAC\1EAE\1EB0\1EB2\1EB4\1EB6\1EB8\1EBA\1EBC\1EBE\1EC0\1EC2\1EC4\1EC6\1EC8\1ECA\1ECC\1ECE\1ED0\1ED2\1ED4\1ED6\1ED8\1EDA\1EDC\1EDE\1EE0\1EE2\1EE4\1EE6\1EE8\1EEA\1EEC\1EEE\1EF0\1EF2\1EF4\1EF6\1EF8\1EFA\1EFC\1EFE\1F08\1F09\1F0A\1F0B\1F0C\1F0D\1F0E\1F0F\1F18\1F19\1F1A\1F1B\1F1C\1F1D\1F28\1F29\1F2A\1F2B\1F2C\1F2D\1F2E\1F2F\1F38\1F39\1F3A\1F3B\1F3C\1F3D\1F3E\1F3F\1F48\1F49\1F4A\1F4B\1F4C\1F4D\1F59\1F5B\1F5D\1F5F\1F68\1F69\1F6A\1F6B\1F6C\1F6D\1F6E\1F6F\1F88\1F89\1F8A\1F8B\1F8C\1F8D\1F8E\1F8F\1F98\1F99\1F9A\1F9B\1F9C\1F9D\1F9E\1F9F\1FA8\1FA9\1FAA\1FAB\1FAC\1FAD\1FAE\1FAF\1FB8\1FB9\1FBA\1FBB\1FBC\1FC8\1FC9\1FCA\1FCB\1FCC\1FD8\1FD9\1FDA\1FDB\1FE8\1FE9\1FEA\1FEB\1FEC\1FF8\1FF9\1FFA\1FFB\1FFC\2126\212A\212B\2132\2160\2161\2162\2163\2164\2165\2166\2167\2168\2169\216A\216B\216C\216D\216E\216F\2183\24B6\24B7\24B8\24B9\24BA\24BB\24BC\24BD\24BE\24BF\24C0\24C1\24C2\24C3\24C4\24C5\24C6\24C7\24C8\24C9\24CA\24CB\24CC\24CD\24CE\24CF\2C00\2C01\2C02\2C03\2C04\2C05\2C06\2C07\2C08\2C09\2C0A\2C0B\2C0C\2C0D\2C0E\2C0F\2C10\2C11\2C12\2C13\2C14\2C15\2C16\2C17\2C18\2C19\2C1A\2C1B\2C1C\2C1D\2C1E\2C1F\2C20\2C21\2C22\2C23\2C24\2C25\2C26\2C27\2C28\2C29\2C2A\2C2B\2C2C\2C2D\2C2E\2C2F\2C60\2C62\2C63\2C64\2C67\2C69\2C6B\2C6D\2C6E\2C6F\2C70\2C72\2C75\2C7E\2C7F\2C80\2C82\2C84\2C86\2C88\2C8A\2C8C\2C8E\2C90\2C92\2C94\2C96\2C98\2C9A\2C9C\2C9E\2CA0\2CA2\2CA4\2CA6\2CA8\2CAA\2CAC\2CAE\2CB0\2CB2\2CB4\2CB6\2CB8\2CBA\2CBC\2CBE\2CC0\2CC2\2CC4\2CC6\2CC8\2CCA\2CCC\2CCE\2CD0\2CD2\2CD4\2CD6\2CD8\2CDA\2CDC\2CDE\2CE0\2CE2\2CEB\2CED\2CF2\A640\A642\A644\A646\A648\A64A\A64C\A64E\A650\A652\A654\A656\A658\A65A\A65C\A65E\A660\A662\A664\A666\A668\A66A\A66C\A680\A682\A684\A686\A688\A68A\A68C\A68E\A690\A692\A694\A696\A698\A69A\A722\A724\A726\A728\A72A\A72C\A72E\A732\A734\A736\A738\A73A\A73C\A73E\A740\A742\A744\A746\A748\A74A\A74C\A74E\A750\A752\A754\A756\A758\A75A\A75C\A75E\A760\A762\A764\A766\A768\A76A\A76C\A76E\A779\A77B\A77D\A77E\A780\A782\A784\A786\A78B\A78D\A790\A792\A796\A798\A79A\A79C\A79E\A7A0\A7A2\A7A4\A7A6\A7A8\A7AA\A7AB\A7AC\A7AD\A7AE\A7B0\A7B1\A7B2\A7B3\A7B4\A7B6\A7B8\A7BA\A7BC\A7BE\A7C0\A7C2\A7C4\A7C5\A7C6\A7C7\A7C9\A7CB\A7CC\A7CE\A7D0\A7D2\A7D4\A7D6\A7D8\A7DA\A7DC\A7F5\FF21\FF22\FF23\FF24\FF25\FF26\FF27\FF28\FF29\FF2A\FF2B\FF2C\FF2D\FF2E\FF2F\FF30\FF31\FF32\FF33\FF34\FF35\FF36\FF37\FF38\FF39\FF3A\+010400\+010401\+010402\+010403\+010404\+010405\+010406\+010407\+010408\+010409\+01040A\+01040B\+01040C\+01040D\+01040E\+01040F\+010410\+010411\+010412\+010413\+010414\+010415\+010416\+010417\+010418\+010419\+01041A\+01041B\+01041C\+01041D\+01041E\+01041F\+010420\+010421\+010422\+010423\+010424\+010425\+010426\+010427\+0104B0\+0104B1\+0104B2\+0104B3\+0104B4\+0104B5\+0104B6\+0104B7\+0104B8\+0104B9\+0104BA\+0104BB\+0104BC\+0104BD\+0104BE\+0104BF\+0104C0\+0104C1\+0104C2\+0104C3\+0104C4\+0104C5\+0104C6\+0104C7\+0104C8\+0104C9\+0104CA\+0104CB\+0104CC\+0104CD\+0104CE\+0104CF\+0104D0\+0104D1\+0104D2\+0104D3\+010570\+010571\+010572\+010573\+010574\+010575\+010576\+010577\+010578\+010579\+01057A\+01057C\+01057D\+01057E\+01057F\+010580\+010581\+010582\+010583\+010584\+010585\+010586\+010587\+010588\+010589\+01058A\+01058C\+01058D\+01058E\+01058F\+010590\+010591\+010592\+010594\+010595\+010C80\+010C81\+010C82\+010C83\+010C84\+010C85\+010C86\+010C87\+010C88\+010C89\+010C8A\+010C8B\+010C8C\+010C8D\+010C8E\+010C8F\+010C90\+010C91\+010C92\+010C93\+010C94\+010C95\+010C96\+010C97\+010C98\+010C99\+010C9A\+010C9B\+010C9C\+010C9D\+010C9E\+010C9F\+010CA0\+010CA1\+010CA2\+010CA3\+010CA4\+010CA5\+010CA6\+010CA7\+010CA8\+010CA9\+010CAA\+010CAB\+010CAC\+010CAD\+010CAE\+010CAF\+010CB0\+010CB1\+010CB2\+010D50\+010D51\+010D52\+010D53\+010D54\+010D55\+010D56\+010D57\+010D58\+010D59\+010D5A\+010D5B\+010D5C\+010D5D\+010D5E\+010D5F\+010D60\+010D61\+010D62\+010D63\+010D64\+010D65\+0118A0\+0118A1\+0118A2\+0118A3\+0118A4\+0118A5\+0118A6\+0118A7\+0118A8\+0118A9\+0118AA\+0118AB\+0118AC\+0118AD\+0118AE\+0118AF\+0118B0\+0118B1\+0118B2\+0118B3\+0118B4\+0118B5\+0118B6\+0118B7\+0118B8\+0118B9\+0118BA\+0118BB\+0118BC\+0118BD\+0118BE\+0118BF\+016E40\+016E41\+016E42\+016E43\+016E44\+016E45\+016E46\+016E47\+016E48\+016E49\+016E4A\+016E4B\+016E4C\+016E4D\+016E4E\+016E4F\+016E50\+016E51\+016E52\+016E53\+016E54\+016E55\+016E56\+016E57\+016E58\+016E59\+016E5A\+016E5B\+016E5C\+016E5D\+016E5E\+016E5F\+016EA0\+016EA1\+016EA2\+016EA3\+016EA4\+016EA5\+016EA6\+016EA7\+016EA8\+016EA9\+016EAA\+016EAB\+016EAC\+016EAD\+016EAE\+016EAF\+016EB0\+016EB1\+016EB2\+016EB3\+016EB4\+016EB5\+016EB6\+016EB7\+016EB8\+01E900\+01E901\+01E902\+01E903\+01E904\+01E905\+01E906\+01E907\+01E908\+01E909\+01E90A\+01E90B\+01E90C\+01E90D\+01E90E\+01E90F\+01E910\+01E911\+01E912\+01E913\+01E914\+01E915\+01E916\+01E917\+01E918\+01E919\+01E91A\+01E91B\+01E91C\+01E91D\+01E91E\+01E91F\+01E920\+01E921',U&'\0061\0062\0063\0064\0065\0066\0067\0068\0069\006A\006B\006C\006D\006E\006F\0070\0071\0072\0073\0074\0075\0076\0077\0078\0079\007A\00E0\00E1\00E2\00E3\00E4\00E5\00E6\00E7\00E8\00E9\00EA\00EB\00EC\00ED\00EE\00EF\00F0\00F1\00F2\00F3\00F4\00F5\00F6\00F8\00F9\00FA\00FB\00FC\00FD\00FE\0101\0103\0105\0107\0109\010B\010D\010F\0111\0113\0115\0117\0119\011B\011D\011F\0121\0123\0125\0127\0129\012B\012D\012F\0069\0133\0135\0137\013A\013C\013E\0140\0142\0144\0146\0148\014B\014D\014F\0151\0153\0155\0157\0159\015B\015D\015F\0161\0163\0165\0167\0169\016B\016D\016F\0171\0173\0175\0177\00FF\017A\017C\017E\0253\0183\0185\0254\0188\0256\0257\018C\01DD\0259\025B\0192\0260\0263\0269\0268\0199\026F\0272\0275\01A1\01A3\01A5\0280\01A8\0283\01AD\0288\01B0\028A\028B\01B4\01B6\0292\01B9\01BD\01C6\01C6\01C9\01C9\01CC\01CC\01CE\01D0\01D2\01D4\01D6\01D8\01DA\01DC\01DF\01E1\01E3\01E5\01E7\01E9\01EB\01ED\01EF\01F3\01F3\01F5\0195\01BF\01F9\01FB\01FD\01FF\0201\0203\0205\0207\0209\020B\020D\020F\0211\0213\0215\0217\0219\021B\021D\021F\019E\0223\0225\0227\0229\022B\022D\022F\0231\0233\2C65\023C\019A\2C66\0242\0180\0289\028C\0247\0249\024B\024D\024F\0371\0373\0377\03F3\03AC\03AD\03AE\03AF\03CC\03CD\03CE\03B1\03B2\03B3\03B4\03B5\03B6\03B7\03B8\03B9\03BA\03BB\03BC\03BD\03BE\03BF\03C0\03C1\03C3\03C4\03C5\03C6\03C7\03C8\03C9\03CA\03CB\03D7\03D9\03DB\03DD\03DF\03E1\03E3\03E5\03E7\03E9\03EB\03ED\03EF\03B8\03F8\03F2\03FB\037B\037C\037D\0450\0451\0452\0453\0454\0455\0456\0457\0458\0459\045A\045B\045C\045D\045E\045F\0430\0431\0432\0433\0434\0435\0436\0437\0438\0439\043A\043B\043C\043D\043E\043F\0440\0441\0442\0443\0444\0445\0446\0447\0448\0449\044A\044B\044C\044D\044E\044F\0461\0463\0465\0467\0469\046B\046D\046F\0471\0473\0475\0477\0479\047B\047D\047F\0481\048B\048D\048F\0491\0493\0495\0497\0499\049B\049D\049F\04A1\04A3\04A5\04A7\04A9\04AB\04AD\04AF\04B1\04B3\04B5\04B7\04B9\04BB\04BD\04BF\04CF\04C2\04C4\04C6\04C8\04CA\04CC\04CE\04D1\04D3\04D5\04D7\04D9\04DB\04DD\04DF\04E1\04E3\04E5\04E7\04E9\04EB\04ED\04EF\04F1\04F3\04F5\04F7\04F9\04FB\04FD\04FF\0501\0503\0505\0507\0509\050B\050D\050F\0511\0513\0515\0517\0519\051B\051D\051F\0521\0523\0525\0527\0529\052B\052D\052F\0561\0562\0563\0564\0565\0566\0567\0568\0569\056A\056B\056C\056D\056E\056F\0570\0571\0572\0573\0574\0575\0576\0577\0578\0579\057A\057B\057C\057D\057E\057F\0580\0581\0582\0583\0584\0585\0586\2D00\2D01\2D02\2D03\2D04\2D05\2D06\2D07\2D08\2D09\2D0A\2D0B\2D0C\2D0D\2D0E\2D0F\2D10\2D11\2D12\2D13\2D14\2D15\2D16\2D17\2D18\2D19\2D1A\2D1B\2D1C\2D1D\2D1E\2D1F\2D20\2D21\2D22\2D23\2D24\2D25\2D27\2D2D\AB70\AB71\AB72\AB73\AB74\AB75\AB76\AB77\AB78\AB79\AB7A\AB7B\AB7C\AB7D\AB7E\AB7F\AB80\AB81\AB82\AB83\AB84\AB85\AB86\AB87\AB88\AB89\AB8A\AB8B\AB8C\AB8D\AB8E\AB8F\AB90\AB91\AB92\AB93\AB94\AB95\AB96\AB97\AB98\AB99\AB9A\AB9B\AB9C\AB9D\AB9E\AB9F\ABA0\ABA1\ABA2\ABA3\ABA4\ABA5\ABA6\ABA7\ABA8\ABA9\ABAA\ABAB\ABAC\ABAD\ABAE\ABAF\ABB0\ABB1\ABB2\ABB3\ABB4\ABB5\ABB6\ABB7\ABB8\ABB9\ABBA\ABBB\ABBC\ABBD\ABBE\ABBF\13F8\13F9\13FA\13FB\13FC\13FD\1C8A\10D0\10D1\10D2\10D3\10D4\10D5\10D6\10D7\10D8\10D9\10DA\10DB\10DC\10DD\10DE\10DF\10E0\10E1\10E2\10E3\10E4\10E5\10E6\10E7\10E8\10E9\10EA\10EB\10EC\10ED\10EE\10EF\10F0\10F1\10F2\10F3\10F4\10F5\10F6\10F7\10F8\10F9\10FA\10FD\10FE\10FF\1E01\1E03\1E05\1E07\1E09\1E0B\1E0D\1E0F\1E11\1E13\1E15\1E17\1E19\1E1B\1E1D\1E1F\1E21\1E23\1E25\1E27\1E29\1E2B\1E2D\1E2F\1E31\1E33\1E35\1E37\1E39\1E3B\1E3D\1E3F\1E41\1E43\1E45\1E47\1E49\1E4B\1E4D\1E4F\1E51\1E53\1E55\1E57\1E59\1E5B\1E5D\1E5F\1E61\1E63\1E65\1E67\1E69\1E6B\1E6D\1E6F\1E71\1E73\1E75\1E77\1E79\1E7B\1E7D\1E7F\1E81\1E83\1E85\1E87\1E89\1E8B\1E8D\1E8F\1E91\1E93\1E95\00DF\1EA1\1EA3\1EA5\1EA7\1EA9\1EAB\1EAD\1EAF\1EB1\1EB3\1EB5\1EB7\1EB9\1EBB\1EBD\1EBF\1EC1\1EC3\1EC5\1EC7\1EC9\1ECB\1ECD\1ECF\1ED1\1ED3\1ED5\1ED7\1ED9\1EDB\1EDD\1EDF\1EE1\1EE3\1EE5\1EE7\1EE9\1EEB\1EED\1EEF\1EF1\1EF3\1EF5\1EF7\1EF9\1EFB\1EFD\1EFF\1F00\1F01\1F02\1F03\1F04\1F05\1F06\1F07\1F10\1F11\1F12\1F13\1F14\1F15\1F20\1F21\1F22\1F23\1F24\1F25\1F26\1F27\1F30\1F31\1F32\1F33\1F34\1F35\1F36\1F37\1F40\1F41\1F42\1F43\1F44\1F45\1F51\1F53\1F55\1F57\1F60\1F61\1F62\1F63\1F64\1F65\1F66\1F67\1F80\1F81\1F82\1F83\1F84\1F85\1F86\1F87\1F90\1F91\1F92\1F93\1F94\1F95\1F96\1F97\1FA0\1FA1\1FA2\1FA3\1FA4\1FA5\1FA6\1FA7\1FB0\1FB1\1F70\1F71\1FB3\1F72\1F73\1F74\1F75\1FC3\1FD0\1FD1\1F76\1F77\1FE0\1FE1\1F7A\1F7B\1FE5\1F78\1F79\1F7C\1F7D\1FF3\03C9\006B\00E5\214E\2170\2171\2172\2173\2174\2175\2176\2177\2178\2179\217A\217B\217C\217D\217E\217F\2184\24D0\24D1\24D2\24D3\24D4\24D5\24D6\24D7\24D8\24D9\24DA\24DB\24DC\24DD\24DE\24DF\24E0\24E1\24E2\24E3\24E4\24E5\24E6\24E7\24E8\24E9\2C30\2C31\2C32\2C33\2C34\2C35\2C36\2C37\2C38\2C39\2C3A\2C3B\2C3C\2C3D\2C3E\2C3F\2C40\2C41\2C42\2C43\2C44\2C45\2C46\2C47\2C48\2C49\2C4A\2C4B\2C4C\2C4D\2C4E\2C4F\2C50\2C51\2C52\2C53\2C54\2C55\2C56\2C57\2C58\2C59\2C5A\2C5B\2C5C\2C5D\2C5E\2C5F\2C61\026B\1D7D\027D\2C68\2C6A\2C6C\0251\0271\0250\0252\2C73\2C76\023F\0240\2C81\2C83\2C85\2C87\2C89\2C8B\2C8D\2C8F\2C91\2C93\2C95\2C97\2C99\2C9B\2C9D\2C9F\2CA1\2CA3\2CA5\2CA7\2CA9\2CAB\2CAD\2CAF\2CB1\2CB3\2CB5\2CB7\2CB9\2CBB\2CBD\2CBF\2CC1\2CC3\2CC5\2CC7\2CC9\2CCB\2CCD\2CCF\2CD1\2CD3\2CD5\2CD7\2CD9\2CDB\2CDD\2CDF\2CE1\2CE3\2CEC\2CEE\2CF3\A641\A643\A645\A647\A649\A64B\A64D\A64F\A651\A653\A655\A657\A659\A65B\A65D\A65F\A661\A663\A665\A667\A669\A66B\A66D\A681\A683\A685\A687\A689\A68B\A68D\A68F\A691\A693\A695\A697\A699\A69B\A723\A725\A727\A729\A72B\A72D\A72F\A733\A735\A737\A739\A73B\A73D\A73F\A741\A743\A745\A747\A749\A74B\A74D\A74F\A751\A753\A755\A757\A759\A75B\A75D\A75F\A761\A763\A765\A767\A769\A76B\A76D\A76F\A77A\A77C\1D79\A77F\A781\A783\A785\A787\A78C\0265\A791\A793\A797\A799\A79B\A79D\A79F\A7A1\A7A3\A7A5\A7A7\A7A9\0266\025C\0261\026C\026A\029E\0287\029D\AB53\A7B5\A7B7\A7B9\A7BB\A7BD\A7BF\A7C1\A7C3\A794\0282\1D8E\A7C8\A7CA\0264\A7CD\A7CF\A7D1\A7D3\A7D5\A7D7\A7D9\A7DB\019B\A7F6\FF41\FF42\FF43\FF44\FF45\FF46\FF47\FF48\FF49\FF4A\FF4B\FF4C\FF4D\FF4E\FF4F\FF50\FF51\FF52\FF53\FF54\FF55\FF56\FF57\FF58\FF59\FF5A\+010428\+010429\+01042A\+01042B\+01042C\+01042D\+01042E\+01042F\+010430\+010431\+010432\+010433\+010434\+010435\+010436\+010437\+010438\+010439\+01043A\+01043B\+01043C\+01043D\+01043E\+01043F\+010440\+010441\+010442\+010443\+010444\+010445\+010446\+010447\+010448\+010449\+01044A\+01044B\+01044C\+01044D\+01044E\+01044F\+0104D8\+0104D9\+0104DA\+0104DB\+0104DC\+0104DD\+0104DE\+0104DF\+0104E0\+0104E1\+0104E2\+0104E3\+0104E4\+0104E5\+0104E6\+0104E7\+0104E8\+0104E9\+0104EA\+0104EB\+0104EC\+0104ED\+0104EE\+0104EF\+0104F0\+0104F1\+0104F2\+0104F3\+0104F4\+0104F5\+0104F6\+0104F7\+0104F8\+0104F9\+0104FA\+0104FB\+010597\+010598\+010599\+01059A\+01059B\+01059C\+01059D\+01059E\+01059F\+0105A0\+0105A1\+0105A3\+0105A4\+0105A5\+0105A6\+0105A7\+0105A8\+0105A9\+0105AA\+0105AB\+0105AC\+0105AD\+0105AE\+0105AF\+0105B0\+0105B1\+0105B3\+0105B4\+0105B5\+0105B6\+0105B7\+0105B8\+0105B9\+0105BB\+0105BC\+010CC0\+010CC1\+010CC2\+010CC3\+010CC4\+010CC5\+010CC6\+010CC7\+010CC8\+010CC9\+010CCA\+010CCB\+010CCC\+010CCD\+010CCE\+010CCF\+010CD0\+010CD1\+010CD2\+010CD3\+010CD4\+010CD5\+010CD6\+010CD7\+010CD8\+010CD9\+010CDA\+010CDB\+010CDC\+010CDD\+010CDE\+010CDF\+010CE0\+010CE1\+010CE2\+010CE3\+010CE4\+010CE5\+010CE6\+010CE7\+010CE8\+010CE9\+010CEA\+010CEB\+010CEC\+010CED\+010CEE\+010CEF\+010CF0\+010CF1\+010CF2\+010D70\+010D71\+010D72\+010D73\+010D74\+010D75\+010D76\+010D77\+010D78\+010D79\+010D7A\+010D7B\+010D7C\+010D7D\+010D7E\+010D7F\+010D80\+010D81\+010D82\+010D83\+010D84\+010D85\+0118C0\+0118C1\+0118C2\+0118C3\+0118C4\+0118C5\+0118C6\+0118C7\+0118C8\+0118C9\+0118CA\+0118CB\+0118CC\+0118CD\+0118CE\+0118CF\+0118D0\+0118D1\+0118D2\+0118D3\+0118D4\+0118D5\+0118D6\+0118D7\+0118D8\+0118D9\+0118DA\+0118DB\+0118DC\+0118DD\+0118DE\+0118DF\+016E60\+016E61\+016E62\+016E63\+016E64\+016E65\+016E66\+016E67\+016E68\+016E69\+016E6A\+016E6B\+016E6C\+016E6D\+016E6E\+016E6F\+016E70\+016E71\+016E72\+016E73\+016E74\+016E75\+016E76\+016E77\+016E78\+016E79\+016E7A\+016E7B\+016E7C\+016E7D\+016E7E\+016E7F\+016EBB\+016EBC\+016EBD\+016EBE\+016EBF\+016EC0\+016EC1\+016EC2\+016EC3\+016EC4\+016EC5\+016EC6\+016EC7\+016EC8\+016EC9\+016ECA\+016ECB\+016ECC\+016ECD\+016ECE\+016ECF\+016ED0\+016ED1\+016ED2\+016ED3\+01E922\+01E923\+01E924\+01E925\+01E926\+01E927\+01E928\+01E929\+01E92A\+01E92B\+01E92C\+01E92D\+01E92E\+01E92F\+01E930\+01E931\+01E932\+01E933\+01E934\+01E935\+01E936\+01E937\+01E938\+01E939\+01E93A\+01E93B\+01E93C\+01E93D\+01E93E\+01E93F\+01E940\+01E941\+01E942\+01E943')
    END;
$$;


--
-- Name: goby_valid_sort_remove_words(text[]); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_valid_sort_remove_words(words text[]) RETURNS boolean
    LANGUAGE plpgsql IMMUTABLE
    AS $$
DECLARE word text;
        seen text[] := '{}';
        whitespace text := U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000';
BEGIN
    IF words IS NULL OR cardinality(words)>32 THEN RETURN false; END IF;
    IF cardinality(words)>0 AND (array_ndims(words)<>1 OR array_lower(words,1)<>1) THEN RETURN false; END IF;
    IF array_position(words,NULL) IS NOT NULL THEN RETURN false; END IF;
    FOREACH word IN ARRAY words LOOP
        IF octet_length(word) NOT BETWEEN 1 AND 128 OR translate(word,U&'\0001\0002\0003\0004\0005\0006\0007\0008\0009\000A\000B\000C\000D\000E\000F\0010\0011\0012\0013\0014\0015\0016\0017\0018\0019\001A\001B\001C\001D\001E\001F\007F\0080\0081\0082\0083\0084\0085\0086\0087\0088\0089\008A\008B\008C\008D\008E\008F\0090\0091\0092\0093\0094\0095\0096\0097\0098\0099\009A\009B\009C\009D\009E\009F','')<>word
           OR translate(word,whitespace,'')<>word OR goby_sort_fold(word)=ANY(seen) THEN RETURN false; END IF;
        seen := array_append(seen,goby_sort_fold(word));
    END LOOP;
    RETURN true;
END $$;


--
-- Name: guard_media_operation_publication(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION guard_media_operation_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.publication_phase NOT IN ('prepared', 'catalog_committed') THEN
        RETURN NEW;
    END IF;
    IF NEW.item_id IS DISTINCT FROM NEW.source_item_id
       OR NEW.library_id IS DISTINCT FROM NEW.source_library_id
       OR NEW.root_id IS DISTINCT FROM NEW.source_root_id THEN
        RAISE EXCEPTION 'media publication requires its live source owners' USING ERRCODE = '55000';
    END IF;
    -- A retained reservation may advance even after the catalog commit. It
    -- must not be admitted again or conflict with its own publication journal.
    IF TG_OP = 'UPDATE' AND OLD.publication_phase IN ('prepared', 'catalog_committed') THEN
        RETURN NEW;
    END IF;
    PERFORM id FROM libraries WHERE id = NEW.source_library_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media publication library is unavailable' USING ERRCODE = '55000';
    END IF;
    PERFORM id FROM library_roots
        WHERE id = NEW.source_root_id AND library_id = NEW.source_library_id FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media publication root is unavailable' USING ERRCODE = '55000';
    END IF;
    PERFORM id FROM items
        WHERE id = NEW.source_item_id AND library_id = NEW.source_library_id
          AND root_id = NEW.source_root_id FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media publication item is unavailable' USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM scan_jobs
               WHERE library_id = NEW.source_library_id AND status IN ('Queued', 'Running')) THEN
        RAISE EXCEPTION 'a scan is active for the media publication library' USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM media_deletion_operations WHERE library_id = NEW.source_library_id) THEN
        RAISE EXCEPTION 'media deletion recovery is pending for this library' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: initialize_catalog_metadata_state(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION initialize_catalog_metadata_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO item_metadata_state(item_id,automatic,source_key,effective,automatic_sort_name_explicit)
    SELECT n.id,
        catalog_metadata_automatic_values(n.name,n.sort_name,n.overview,
            n.type,n.index_number,n.parent_index_number,n.local_metadata),
        catalog_metadata_source_key(n),
        n.local_metadata,
        COALESCE(n.local_metadata->>'SortName','')<>'' OR n.sort_name<>goby_sort_fold(n.name)
    FROM new_items n
    ON CONFLICT(item_id) DO NOTHING;
    RETURN NULL;
END;
$$;


--
-- Name: preserve_media_operation_request(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION preserve_media_operation_request() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF ROW(NEW.id, NEW.kind, NEW.source_item_id, NEW.source_library_id, NEW.source_root_id,
           NEW.media_source_id, NEW.source_revision, NEW.stream_index,
           NEW.parameters, NEW.source_snapshot, NEW.execution_snapshot,
           NEW.request_actor_id, NEW.request_credential_id, NEW.request_id, NEW.request_fingerprint)
       IS DISTINCT FROM
       ROW(OLD.id, OLD.kind, OLD.source_item_id, OLD.source_library_id, OLD.source_root_id,
           OLD.media_source_id, OLD.source_revision, OLD.stream_index,
           OLD.parameters, OLD.source_snapshot, OLD.execution_snapshot,
           OLD.request_actor_id, OLD.request_credential_id, OLD.request_id, OLD.request_fingerprint) THEN
        RAISE EXCEPTION 'media operation request evidence is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_analysis_snapshot_update(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_analysis_snapshot_update() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN RAISE EXCEPTION 'analysis admission snapshot is immutable'; END $$;


--
-- Name: prevent_deletions_during_media_publication(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_deletions_during_media_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM id FROM libraries WHERE id = NEW.library_id FOR KEY SHARE;
    IF EXISTS (SELECT 1 FROM media_operations
               WHERE source_library_id = NEW.library_id
                 AND publication_phase IN ('prepared', 'catalog_committed')) THEN
        RAISE EXCEPTION 'media publication recovery is pending for this library' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_owner_changes_during_media_publication(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_owner_changes_during_media_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_TABLE_NAME = 'library_roots' THEN
        IF EXISTS (SELECT 1 FROM media_operations
                   WHERE source_root_id = OLD.id
                     AND publication_phase IN ('prepared', 'catalog_committed')) THEN
            RAISE EXCEPTION 'media publication recovery is pending for this root' USING ERRCODE = '55000';
        END IF;
    ELSIF TG_TABLE_NAME = 'items' THEN
        IF EXISTS (SELECT 1 FROM media_operations
                   WHERE source_item_id = OLD.id
                     AND publication_phase IN ('prepared', 'catalog_committed')) THEN
            RAISE EXCEPTION 'media publication recovery is pending for this item' USING ERRCODE = '55000';
        END IF;
    ELSIF TG_TABLE_NAME = 'libraries' THEN
        IF EXISTS (SELECT 1 FROM media_operations
                   WHERE source_library_id = OLD.id
                     AND publication_phase IN ('prepared', 'catalog_committed')) THEN
            RAISE EXCEPTION 'media publication recovery is pending for this library' USING ERRCODE = '55000';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_root_changes_during_media_deletion(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_root_changes_during_media_deletion() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM media_deletion_operations WHERE root_id = OLD.id) THEN
        RAISE EXCEPTION 'media deletion recovery is pending for this root' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_scans_during_media_deletion(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_scans_during_media_deletion() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.status IN ('Queued', 'Running') THEN
        PERFORM id FROM libraries WHERE id = NEW.library_id FOR KEY SHARE;
        IF EXISTS (SELECT 1 FROM media_deletion_operations WHERE library_id = NEW.library_id) THEN
            RAISE EXCEPTION 'media deletion recovery is pending for this library' USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_scans_during_media_publication(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION prevent_scans_during_media_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.status IN ('Queued', 'Running') THEN
        PERFORM id FROM libraries WHERE id = NEW.library_id FOR KEY SHARE;
        IF EXISTS (SELECT 1 FROM media_operations
                   WHERE source_library_id = NEW.library_id
                     AND publication_phase IN ('prepared', 'catalog_committed')) THEN
            RAISE EXCEPTION 'media publication recovery is pending for this library' USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: refresh_item_media_operation_source_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION refresh_item_media_operation_source_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    source_binding_revision bigint;
BEGIN
    IF NEW.media IS NULL OR NEW.root_id IS NULL THEN
        NEW.media_operation_source_revision := NULL;
        NEW.media_operation_source_binding_revision := NULL;
        RETURN NEW;
    END IF;
    SELECT root.binding_revision INTO source_binding_revision
    FROM library_roots root WHERE root.id = NEW.root_id;
    NEW.media_operation_source_binding_revision := source_binding_revision;
    NEW.media_operation_source_revision := 'media-operation-source-v1-' || md5(jsonb_build_array(
        NEW.root_id, NEW.relative_path, NEW.file_identity, NEW.file_size,
        extract(epoch FROM NEW.modified_at), NEW.media, source_binding_revision)::text);
    RETURN NEW;
END
$$;


--
-- Name: set_catalog_entity_name_hash(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION set_catalog_entity_name_hash() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.normalized_hash := sha256(convert_to(lower(btrim(NEW.name)), 'UTF8'));
    RETURN NEW;
END;
$$;


--
-- Name: sync_catalog_item_entities(text, jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION sync_catalog_item_entities(p_item_id text, p_metadata jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $_$
BEGIN
    DELETE FROM item_entities WHERE item_id = p_item_id;

    WITH raw_values AS (
        SELECT facets.kind, entry.value #>> '{}' AS name, entry.ordinality::integer AS position,
            ''::text AS role, ''::text AS credit_type, NULL::integer AS sort_order,
            0::integer AS source_priority
        FROM (VALUES ('Genre', 'Genres'), ('Tag', 'Tags'), ('Studio', 'Studios')) AS facets(kind, field)
        CROSS JOIN LATERAL jsonb_array_elements(
            CASE WHEN jsonb_typeof(p_metadata -> facets.field) = 'array'
                THEN p_metadata -> facets.field ELSE '[]'::jsonb END
        ) WITH ORDINALITY AS entry(value, ordinality)
        WHERE jsonb_typeof(entry.value) = 'string'
        UNION ALL
        SELECT 'Person', entry.value ->> 'Name', entry.ordinality::integer,
            CASE WHEN jsonb_typeof(entry.value -> 'Role') = 'string' THEN entry.value ->> 'Role' ELSE '' END,
            CASE WHEN jsonb_typeof(entry.value -> 'Type') = 'string' THEN entry.value ->> 'Type' ELSE '' END,
            CASE WHEN jsonb_typeof(entry.value -> 'SortOrder') = 'number'
                AND (entry.value ->> 'SortOrder') ~ '^[0-9]{1,10}$'
                THEN CASE WHEN (entry.value ->> 'SortOrder')::numeric <= 2147483647
                    THEN (entry.value ->> 'SortOrder')::integer ELSE NULL END
                ELSE NULL END,
            0::integer
        FROM jsonb_array_elements(
            CASE WHEN jsonb_typeof(p_metadata -> 'People') = 'array'
                THEN p_metadata -> 'People' ELSE '[]'::jsonb END
        ) WITH ORDINALITY AS entry(value, ordinality)
        WHERE jsonb_typeof(entry.value) = 'object' AND jsonb_typeof(entry.value -> 'Name') = 'string'
        UNION ALL
        SELECT 'MusicArtist', entry.value #>> '{}', entry.ordinality::integer,
            ''::text, credits.credit_type, NULL::integer, credits.source_priority
        FROM (VALUES ('Artist', 'Artists', 1), ('AlbumArtist', 'AlbumArtists', 2))
            AS credits(credit_type, field, source_priority)
        CROSS JOIN LATERAL jsonb_array_elements(
            CASE WHEN jsonb_typeof(p_metadata -> credits.field) = 'array'
                THEN p_metadata -> credits.field ELSE '[]'::jsonb END
        ) WITH ORDINALITY AS entry(value, ordinality)
        WHERE jsonb_typeof(entry.value) = 'string'
    ), valid_values AS (
        SELECT kind, btrim(name) AS display_name, lower(btrim(name)) AS normalized_name,
            position, role, credit_type, sort_order, source_priority
        FROM raw_values WHERE btrim(name) <> '' AND octet_length(name) <= 65536
    ), retained_values AS (
        SELECT DISTINCT ON (kind, normalized_name, credit_type) * FROM valid_values
        WHERE kind <> 'Person' ORDER BY kind, normalized_name, credit_type, position
    ), associations AS (
        SELECT * FROM retained_values
        UNION ALL
        SELECT * FROM valid_values WHERE kind = 'Person'
    ), desired_entities AS MATERIALIZED (
        SELECT DISTINCT ON (kind, normalized_name) kind, display_name, normalized_name,
            sha256(convert_to(normalized_name, 'UTF8')) AS normalized_hash
        FROM associations
        ORDER BY kind, normalized_name, source_priority, position, credit_type
    ), existing_entities AS MATERIALIZED (
        -- Protect both the matched identity and its spelling until this owner
        -- commits. SHARE also conflicts with updates that do not change a key.
        SELECT entity.id, entity.kind, entity.normalized_name
        FROM catalog_entities entity JOIN desired_entities desired
            ON entity.kind = desired.kind AND entity.normalized_hash = desired.normalized_hash
            AND entity.normalized_name = desired.normalized_name
        ORDER BY entity.kind, entity.normalized_name
        FOR SHARE OF entity
    ), inserted_entities AS (
        INSERT INTO catalog_entities (kind, name)
        SELECT desired.kind, desired.display_name FROM desired_entities desired
        WHERE NOT EXISTS (
            SELECT 1 FROM existing_entities entity
            WHERE entity.kind = desired.kind AND entity.normalized_name = desired.normalized_name
        )
        ORDER BY desired.kind, desired.normalized_name
        -- A digest collision still fails instead of merging distinct names.
        -- Artist spelling wins a first-insert tie with an album-artist credit.
        ON CONFLICT (kind, normalized_hash) DO UPDATE SET name = CASE
            WHEN catalog_entities.normalized_name = EXCLUDED.normalized_name THEN catalog_entities.name
            ELSE NULL END
        RETURNING id, kind, normalized_name
    ), saved_entities AS (
        SELECT id, kind, normalized_name FROM existing_entities
        UNION ALL
        SELECT id, kind, normalized_name FROM inserted_entities
    )
    INSERT INTO item_entities (item_id, entity_id, position, display_name, role, credit_type, sort_order, credit_group)
    SELECT p_item_id, entity.id, source.position, source.display_name, source.role, source.credit_type, source.sort_order,
        source.source_priority::smallint
    FROM associations source JOIN saved_entities entity
        ON entity.kind = source.kind AND entity.normalized_name = source.normalized_name;
END;
$_$;


--
-- Name: activity_entries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE activity_entries (
    id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    action text NOT NULL,
    severity text NOT NULL,
    source text NOT NULL,
    actor_kind text NOT NULL,
    actor_id text DEFAULT ''::text NOT NULL,
    actor_credential_id text DEFAULT ''::text NOT NULL,
    resource_kind text NOT NULL,
    resource_id text NOT NULL,
    request_id text DEFAULT ''::text NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    affected_count bigint DEFAULT 0 NOT NULL,
    state text DEFAULT ''::text NOT NULL,
    changed_fields text[] DEFAULT '{}'::text[] NOT NULL,
    previous_revision bigint DEFAULT 0 NOT NULL,
    observation_fingerprint text DEFAULT ''::text NOT NULL,
    CONSTRAINT activity_entries_action_check CHECK (((action = ANY (ARRAY['user.created'::text, 'user.updated'::text, 'user.deleted'::text, 'user.password_reset'::text, 'session.login'::text, 'session.revoked'::text, 'application_key.created'::text, 'application_key.revealed'::text, 'application_key.revoked'::text, 'device.updated'::text, 'device.removed'::text, 'library.created'::text, 'library.updated'::text, 'library.removed'::text, 'scan.requested'::text, 'scan.cancel_requested'::text, 'scan.finished'::text, 'metadata.updated'::text, 'item.deleted'::text, 'subtitle.deleted'::text, 'settings.updated'::text, 'task.admitted'::text, 'task.cancel_requested'::text, 'task.finished'::text, 'task.schedule_updated'::text, 'backup.requested'::text, 'backup.cancel_requested'::text, 'backup.finished'::text, 'backup.imported'::text, 'backup.delete_requested'::text, 'backup.deleted'::text, 'backup.downloaded'::text, 'restore.requested'::text, 'restore.planned'::text, 'restore.apply_requested'::text, 'restore.applied'::text, 'restore.rollback_requested'::text, 'restore.cancel_requested'::text, 'restore.failed'::text, 'library.root_binding.updated'::text])) OR (action = 'backup.published'::text) OR (action = ANY (ARRAY['playback.started'::text, 'playback.stopped'::text])))),
    CONSTRAINT activity_entries_action_resource_check CHECK ((((action = ANY (ARRAY['user.created'::text, 'user.updated'::text, 'user.deleted'::text, 'user.password_reset'::text])) AND (resource_kind = 'user'::text)) OR ((action = ANY (ARRAY['session.login'::text, 'session.revoked'::text])) AND (resource_kind = 'session'::text)) OR ((action = ANY (ARRAY['application_key.created'::text, 'application_key.revealed'::text, 'application_key.revoked'::text])) AND (resource_kind = 'application_key'::text)) OR ((action = ANY (ARRAY['device.updated'::text, 'device.removed'::text])) AND (resource_kind = 'device'::text)) OR ((action = ANY (ARRAY['library.created'::text, 'library.updated'::text, 'library.removed'::text])) AND (resource_kind = 'library'::text)) OR ((action = ANY (ARRAY['scan.requested'::text, 'scan.cancel_requested'::text, 'scan.finished'::text])) AND (resource_kind = 'scan'::text)) OR ((action = ANY (ARRAY['metadata.updated'::text, 'item.deleted'::text, 'subtitle.deleted'::text])) AND (resource_kind = 'item'::text)) OR ((action = 'settings.updated'::text) AND (resource_kind = 'settings'::text)) OR ((action = ANY (ARRAY['task.admitted'::text, 'task.cancel_requested'::text, 'task.finished'::text])) AND (resource_kind = 'task_run'::text)) OR ((action = 'task.schedule_updated'::text) AND (resource_kind = 'task'::text)) OR ((action = ANY (ARRAY['backup.requested'::text, 'backup.cancel_requested'::text, 'backup.finished'::text, 'backup.imported'::text, 'backup.delete_requested'::text, 'backup.deleted'::text, 'backup.downloaded'::text])) AND (resource_kind = 'backup'::text)) OR ((action = ANY (ARRAY['restore.requested'::text, 'restore.planned'::text, 'restore.apply_requested'::text, 'restore.applied'::text, 'restore.rollback_requested'::text, 'restore.cancel_requested'::text, 'restore.failed'::text])) AND (resource_kind = 'restore'::text)) OR ((action = 'library.root_binding.updated'::text) AND (resource_kind = 'library_root'::text)) OR ((action = 'backup.published'::text) AND (resource_kind = 'backup'::text)) OR ((action = ANY (ARRAY['playback.started'::text, 'playback.stopped'::text])) AND (resource_kind = 'item'::text)))),
    CONSTRAINT activity_entries_actor_kind_check CHECK ((actor_kind = ANY (ARRAY['user'::text, 'application_key'::text, 'system'::text]))),
    CONSTRAINT activity_entries_affected_count_check CHECK ((affected_count >= 0)),
    CONSTRAINT activity_entries_backup_publication_fact_check CHECK (((action <> 'backup.published'::text) OR ((source = 'system'::text) AND (actor_kind = 'system'::text) AND (actor_id = ''::text) AND (actor_credential_id = ''::text) AND (resource_kind = 'backup'::text) AND (state = 'completed'::text) AND (revision = 0) AND (previous_revision = 0) AND (affected_count = 0) AND (cardinality(changed_fields) = 0) AND ((observation_fingerprint COLLATE "C") ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT activity_entries_changed_fields_check CHECK (((cardinality(changed_fields) <= 40) AND (array_position(changed_fields, NULL::text) IS NULL) AND ((cardinality(changed_fields) = 0) OR (array_ndims(changed_fields) = 1)))),
    CONSTRAINT activity_entries_check CHECK ((((actor_kind = 'system'::text) AND (actor_id = ''::text) AND (actor_credential_id = ''::text)) OR ((actor_kind = ANY (ARRAY['user'::text, 'application_key'::text])) AND (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$'::text) AND ((actor_credential_id = ''::text) OR (actor_credential_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$'::text))))),
    CONSTRAINT activity_entries_check3 CHECK (((cardinality(changed_fields) = 0) OR ((action = ANY (ARRAY['user.created'::text, 'user.updated'::text])) AND (changed_fields <@ ARRAY['Name'::text, 'IsAdministrator'::text, 'IsDisabled'::text, 'Policy'::text, 'EnableAllFolders'::text, 'EnabledFolders'::text, 'EnableMediaPlayback'::text, 'EnablePlaybackRemuxing'::text, 'EnableAudioPlaybackTranscoding'::text, 'EnableVideoPlaybackTranscoding'::text])) OR ((action = 'device.updated'::text) AND (changed_fields <@ ARRAY['CustomName'::text])) OR ((action = 'metadata.updated'::text) AND (changed_fields <@ ARRAY['Name'::text, 'SortName'::text, 'Overview'::text, 'OriginalTitle'::text, 'OfficialRating'::text, 'ProductionYear'::text, 'IndexNumber'::text, 'ParentIndexNumber'::text, 'PremiereDate'::text, 'CommunityRating'::text, 'ProviderIds'::text, 'Genres'::text, 'Tags'::text, 'Studios'::text, 'People'::text, 'Album'::text, 'Artists'::text, 'AlbumArtists'::text, 'Status'::text, 'EndDate'::text, 'AirsBeforeSeasonNumber'::text, 'AirsAfterSeasonNumber'::text, 'AirsBeforeEpisodeNumber'::text, 'LockedFields'::text, 'Overrides'::text])) OR ((action = 'settings.updated'::text) AND (changed_fields <@ ARRAY['ServerName'::text, 'ServerNameMode'::text, 'MaxBitrate'::text, 'MaxWidth'::text, 'MaxHeight'::text, 'MaxAudioChannels'::text, 'TranscodingMaxWidth'::text, 'Management'::text, 'Runtime'::text, 'Sorting'::text])) OR ((action = 'task.schedule_updated'::text) AND (changed_fields <@ ARRAY['Triggers'::text, 'ScheduleTimezone'::text])))),
    CONSTRAINT activity_entries_playback_fact_check CHECK (((action <> ALL (ARRAY['playback.started'::text, 'playback.stopped'::text])) OR ((severity = 'Info'::text) AND (source = ANY (ARRAY['native'::text, 'emby'::text])) AND (actor_kind = ANY (ARRAY['user'::text, 'application_key'::text])) AND ((source <> 'native'::text) OR (actor_kind = 'user'::text)) AND (actor_credential_id <> ''::text) AND (resource_kind = 'item'::text) AND (state = ''::text) AND (revision = 0) AND (previous_revision = 0) AND (affected_count = 0) AND (cardinality(changed_fields) = 0) AND ((observation_fingerprint COLLATE "C") ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT activity_entries_request_id_check CHECK (((request_id = ''::text) OR (request_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$'::text))),
    CONSTRAINT activity_entries_resource_id_check CHECK ((resource_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$'::text)),
    CONSTRAINT activity_entries_resource_kind_check CHECK ((resource_kind = ANY (ARRAY['user'::text, 'session'::text, 'application_key'::text, 'device'::text, 'library'::text, 'scan'::text, 'item'::text, 'settings'::text, 'task'::text, 'task_run'::text, 'backup'::text, 'restore'::text, 'library_root'::text]))),
    CONSTRAINT activity_entries_revision_check CHECK ((revision >= 0)),
    CONSTRAINT activity_entries_root_binding_fact_check CHECK ((((action = 'library.root_binding.updated'::text) AND (source = 'native'::text) AND (actor_kind = 'user'::text) AND (previous_revision >= 1) AND (previous_revision < '9223372036854775807'::bigint) AND ((revision)::numeric = ((previous_revision)::numeric + (1)::numeric)) AND (octet_length(observation_fingerprint) = 64) AND ((observation_fingerprint COLLATE "C") ~ '^[0-9a-f]{64}$'::text) AND (affected_count = 0) AND (state = ''::text) AND (cardinality(changed_fields) = 0)) OR ((action <> 'library.root_binding.updated'::text) AND (previous_revision = 0) AND (observation_fingerprint = ''::text)) OR (action = 'backup.published'::text) OR (action = ANY (ARRAY['playback.started'::text, 'playback.stopped'::text])))),
    CONSTRAINT activity_entries_severity_check CHECK ((severity = ANY (ARRAY['Debug'::text, 'Info'::text, 'Warn'::text, 'Error'::text, 'Fatal'::text]))),
    CONSTRAINT activity_entries_source_check CHECK ((source = ANY (ARRAY['native'::text, 'emby'::text, 'system'::text]))),
    CONSTRAINT activity_entries_state_check CHECK ((state = ANY (ARRAY[''::text, 'completed'::text, 'failed'::text, 'cancelled'::text, 'interrupted'::text]))),
    CONSTRAINT activity_entries_terminal_state_check CHECK ((((action = ANY (ARRAY['scan.finished'::text, 'task.finished'::text, 'backup.finished'::text])) AND (state = ANY (ARRAY['completed'::text, 'failed'::text, 'cancelled'::text, 'interrupted'::text]))) OR ((action = 'restore.applied'::text) AND (state = 'completed'::text)) OR ((action = 'restore.failed'::text) AND (state = 'failed'::text)) OR ((action <> ALL (ARRAY['scan.finished'::text, 'task.finished'::text, 'backup.finished'::text, 'restore.applied'::text, 'restore.failed'::text])) AND (state = ''::text)) OR ((action = 'backup.published'::text) AND (state = 'completed'::text))))
);


--
-- Name: activity_entries_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE activity_entries ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME activity_entries_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: admin_notification_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE admin_notification_deliveries (
    id text NOT NULL,
    destination_id text NOT NULL,
    destination_revision bigint NOT NULL,
    source_key text NOT NULL,
    event_kind text NOT NULL,
    payload jsonb NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    due_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    lease_id text DEFAULT ''::text NOT NULL,
    lease_until timestamp with time zone,
    outcome text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT admin_notification_deliveries_attempts_check CHECK (((attempts >= 0) AND (attempts <= 3))),
    CONSTRAINT admin_notification_deliveries_check CHECK ((((state = 'sending'::text) AND (lease_id <> ''::text) AND (lease_until IS NOT NULL)) OR ((state <> 'sending'::text) AND (lease_id = ''::text) AND (lease_until IS NULL)))),
    CONSTRAINT admin_notification_deliveries_destination_revision_check CHECK ((destination_revision > 0)),
    CONSTRAINT admin_notification_deliveries_event_kind_check CHECK ((event_kind = ANY (ARRAY['UserChanges'::text, 'SignIn'::text, 'LibraryChanges'::text, 'ScanFinished'::text, 'TaskFinished'::text, 'BackupFinished'::text, 'MetadataChanges'::text, 'Test'::text]))),
    CONSTRAINT admin_notification_deliveries_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT admin_notification_deliveries_lease_id_check CHECK ((octet_length(lease_id) = ANY (ARRAY[0, 32]))),
    CONSTRAINT admin_notification_deliveries_outcome_check CHECK ((octet_length(outcome) <= 64)),
    CONSTRAINT admin_notification_deliveries_payload_check CHECK (((jsonb_typeof(payload) = 'object'::text) AND (octet_length((payload)::text) <= 4096))),
    CONSTRAINT admin_notification_deliveries_source_key_check CHECK (((octet_length(source_key) >= 1) AND (octet_length(source_key) <= 80))),
    CONSTRAINT admin_notification_deliveries_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'sending'::text, 'delivered'::text, 'failed'::text, 'cancelled'::text])))
);


--
-- Name: admin_notification_destinations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE admin_notification_destinations (
    id text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    name text NOT NULL,
    transport text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    event_ids text[] NOT NULL,
    allowed_networks text[] DEFAULT '{}'::text[] NOT NULL,
    endpoint text DEFAULT ''::text NOT NULL,
    smtp_config jsonb NOT NULL,
    owner_user_id text NOT NULL,
    secret_generation bigint DEFAULT 1 NOT NULL,
    secret_ciphertext bytea,
    last_outcome text DEFAULT ''::text NOT NULL,
    last_delivered_at timestamp with time zone,
    dropped_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT admin_notification_destinations_allowed_networks_check CHECK (((cardinality(allowed_networks) <= 32) AND (array_position(allowed_networks, NULL::text) IS NULL))),
    CONSTRAINT admin_notification_destinations_check CHECK (((NOT enabled) OR (transport <> 'webhook'::text) OR ((endpoint <> ''::text) AND (secret_ciphertext IS NOT NULL)))),
    CONSTRAINT admin_notification_destinations_dropped_count_check CHECK ((dropped_count >= 0)),
    CONSTRAINT admin_notification_destinations_endpoint_check CHECK ((octet_length(endpoint) <= 2048)),
    CONSTRAINT admin_notification_destinations_event_ids_check CHECK ((((cardinality(event_ids) >= 1) AND (cardinality(event_ids) <= 7)) AND (array_position(event_ids, NULL::text) IS NULL) AND (event_ids <@ ARRAY['UserChanges'::text, 'SignIn'::text, 'LibraryChanges'::text, 'ScanFinished'::text, 'TaskFinished'::text, 'BackupFinished'::text, 'MetadataChanges'::text]))),
    CONSTRAINT admin_notification_destinations_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT admin_notification_destinations_last_outcome_check CHECK ((octet_length(last_outcome) <= 64)),
    CONSTRAINT admin_notification_destinations_name_check CHECK (((octet_length(name) >= 1) AND (octet_length(name) <= 120))),
    CONSTRAINT admin_notification_destinations_revision_check CHECK ((revision > 0)),
    CONSTRAINT admin_notification_destinations_secret_ciphertext_check CHECK (((octet_length(secret_ciphertext) >= 48) AND (octet_length(secret_ciphertext) <= 2080))),
    CONSTRAINT admin_notification_destinations_secret_generation_check CHECK ((secret_generation > 0)),
    CONSTRAINT admin_notification_destinations_smtp_config_check CHECK (((jsonb_typeof(smtp_config) = 'object'::text) AND (octet_length((smtp_config)::text) <= 8192))),
    CONSTRAINT admin_notification_destinations_transport_check CHECK ((transport = ANY (ARRAY['webhook'::text, 'smtp'::text])))
);


--
-- Name: analysis_credits_detection_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_credits_detection_sources (
    item_id text NOT NULL,
    source_item_id text NOT NULL,
    library_id text NOT NULL,
    root_id text NOT NULL,
    source_revision text NOT NULL,
    hierarchy_revision text NOT NULL,
    episode_key text NOT NULL,
    content_sha256 text DEFAULT ''::text NOT NULL,
    CONSTRAINT analysis_credits_detection_sources_content_sha256_check CHECK (((content_sha256 = ''::text) OR (content_sha256 ~ '^[0-9a-f]{64}$'::text)))
);


--
-- Name: analysis_credits_detections; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_credits_detections (
    item_id text NOT NULL,
    revision bigint NOT NULL,
    source_revision text NOT NULL,
    profile_fingerprint text NOT NULL,
    profile_revision bigint NOT NULL,
    publication_epoch bigint NOT NULL,
    child_id text NOT NULL,
    cohort_revision text NOT NULL,
    status text NOT NULL,
    result jsonb NOT NULL,
    start_ticks bigint,
    end_ticks bigint,
    auto_published boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_credits_detections_check CHECK (((start_ticks IS NULL) = (end_ticks IS NULL))),
    CONSTRAINT analysis_credits_detections_check1 CHECK (((status = 'qualified'::text) = (start_ticks IS NOT NULL))),
    CONSTRAINT analysis_credits_detections_check2 CHECK (((start_ticks IS NULL) OR ((start_ticks >= 0) AND (end_ticks > start_ticks) AND (end_ticks <= '432000000000'::bigint)))),
    CONSTRAINT analysis_credits_detections_check3 CHECK (((NOT auto_published) OR (status = 'qualified'::text))),
    CONSTRAINT analysis_credits_detections_cohort_revision_check CHECK ((cohort_revision ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_credits_detections_profile_fingerprint_check CHECK ((profile_fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_credits_detections_profile_revision_check CHECK ((profile_revision > 0)),
    CONSTRAINT analysis_credits_detections_publication_epoch_check CHECK ((publication_epoch > 0)),
    CONSTRAINT analysis_credits_detections_result_check CHECK (((jsonb_typeof(result) = 'object'::text) AND (octet_length((result)::text) <= 131072))),
    CONSTRAINT analysis_credits_detections_revision_check CHECK ((revision > 0)),
    CONSTRAINT analysis_credits_detections_status_check CHECK ((status = ANY (ARRAY['qualified'::text, 'no_result'::text])))
);


--
-- Name: analysis_detection_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_detection_sources (
    item_id text NOT NULL,
    source_item_id text NOT NULL,
    library_id text NOT NULL,
    root_id text NOT NULL,
    source_revision text NOT NULL,
    hierarchy_revision text NOT NULL,
    episode_key text NOT NULL,
    content_sha256 text NOT NULL,
    CONSTRAINT analysis_detection_sources_content_sha256_check CHECK ((content_sha256 ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: analysis_detections; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_detections (
    item_id text NOT NULL,
    revision bigint NOT NULL,
    source_revision text NOT NULL,
    profile_fingerprint text NOT NULL,
    profile_revision bigint NOT NULL,
    publication_epoch bigint NOT NULL,
    child_id text NOT NULL,
    cohort_revision text NOT NULL,
    status text NOT NULL,
    result jsonb NOT NULL,
    start_ticks bigint,
    end_ticks bigint,
    auto_published boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_detections_check CHECK (((start_ticks IS NULL) = (end_ticks IS NULL))),
    CONSTRAINT analysis_detections_check1 CHECK (((start_ticks IS NULL) OR ((start_ticks >= 0) AND (end_ticks > start_ticks) AND (end_ticks <= '432000000000'::bigint)))),
    CONSTRAINT analysis_detections_check2 CHECK (((NOT auto_published) OR ((status = 'qualified'::text) AND (start_ticks IS NOT NULL)))),
    CONSTRAINT analysis_detections_cohort_revision_check CHECK ((cohort_revision ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_detections_profile_fingerprint_check CHECK ((profile_fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_detections_profile_revision_check CHECK ((profile_revision > 0)),
    CONSTRAINT analysis_detections_publication_epoch_check CHECK ((publication_epoch > 0)),
    CONSTRAINT analysis_detections_result_check CHECK (((jsonb_typeof(result) = 'object'::text) AND (octet_length((result)::text) <= 131072))),
    CONSTRAINT analysis_detections_revision_check CHECK ((revision > 0)),
    CONSTRAINT analysis_detections_status_check CHECK ((status = ANY (ARRAY['qualified'::text, 'review'::text, 'no_result'::text])))
);


--
-- Name: analysis_feature_cache; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_feature_cache (
    cache_key text NOT NULL,
    item_id text NOT NULL,
    source_revision text NOT NULL,
    profile_fingerprint text NOT NULL,
    content_sha256 text NOT NULL,
    algorithm_profile text NOT NULL,
    duration_ticks bigint NOT NULL,
    payload bytea NOT NULL,
    bytes bigint NOT NULL,
    last_used_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_feature_cache_algorithm_profile_check CHECK (((octet_length(algorithm_profile) >= 1) AND (octet_length(algorithm_profile) <= 512))),
    CONSTRAINT analysis_feature_cache_cache_key_check CHECK ((cache_key ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_feature_cache_check CHECK ((bytes = octet_length(payload))),
    CONSTRAINT analysis_feature_cache_content_sha256_check CHECK ((content_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_feature_cache_duration_ticks_check CHECK (((duration_ticks >= 1) AND (duration_ticks <= '432000000000'::bigint))),
    CONSTRAINT analysis_feature_cache_payload_check CHECK (((octet_length(payload) >= 1) AND (octet_length(payload) <= 524288))),
    CONSTRAINT analysis_feature_cache_profile_fingerprint_check CHECK ((profile_fingerprint ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: analysis_intro_audit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_intro_audit (
    id bigint NOT NULL,
    item_id text NOT NULL,
    revision bigint NOT NULL,
    source_revision text NOT NULL,
    profile_fingerprint text NOT NULL,
    action text NOT NULL,
    evidence jsonb NOT NULL,
    actor_id text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_intro_audit_action_check CHECK ((action = ANY (ARRAY['qualified'::text, 'review'::text, 'no_result'::text, 'accept'::text, 'reject'::text, 'reset'::text]))),
    CONSTRAINT analysis_intro_audit_evidence_check CHECK (((jsonb_typeof(evidence) = 'object'::text) AND (octet_length((evidence)::text) <= 131072))),
    CONSTRAINT analysis_intro_audit_profile_fingerprint_check CHECK (((profile_fingerprint = ''::text) OR (profile_fingerprint ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT analysis_intro_audit_revision_check CHECK ((revision > 0))
);


--
-- Name: analysis_intro_audit_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE analysis_intro_audit ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME analysis_intro_audit_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: analysis_intro_decisions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_intro_decisions (
    item_id text NOT NULL,
    revision bigint NOT NULL,
    source_revision text NOT NULL,
    rejected boolean NOT NULL,
    updated_by text,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_intro_decisions_revision_check CHECK ((revision > 0))
);


--
-- Name: analysis_preview_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_preview_state (
    item_id text NOT NULL,
    revision bigint NOT NULL,
    CONSTRAINT analysis_preview_state_revision_check CHECK ((revision > 0))
);


--
-- Name: analysis_previews; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_previews (
    item_id text NOT NULL,
    width integer NOT NULL,
    revision bigint NOT NULL,
    source_revision text NOT NULL,
    profile_fingerprint text NOT NULL,
    profile_revision bigint NOT NULL,
    publication_epoch bigint NOT NULL,
    child_id text NOT NULL,
    cache_key text NOT NULL,
    seal text NOT NULL,
    height integer NOT NULL,
    content_sha256 text NOT NULL,
    bytes bigint NOT NULL,
    frame_count integer NOT NULL,
    interval_ticks bigint NOT NULL,
    timeline bytea NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT analysis_previews_bytes_check CHECK (((bytes >= 1) AND (bytes <= 134217728))),
    CONSTRAINT analysis_previews_cache_key_check CHECK ((cache_key ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_previews_check CHECK ((octet_length(timeline) = (frame_count * 16))),
    CONSTRAINT analysis_previews_check1 CHECK ((bytes >= (72 + ((12)::bigint * frame_count)))),
    CONSTRAINT analysis_previews_content_sha256_check CHECK ((content_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_previews_frame_count_check CHECK (((frame_count >= 1) AND (frame_count <= 4096))),
    CONSTRAINT analysis_previews_height_check CHECK (((height >= 1) AND (height <= 2048))),
    CONSTRAINT analysis_previews_interval_ticks_check CHECK (((interval_ticks >= 20000000) AND (interval_ticks <= 1200000000))),
    CONSTRAINT analysis_previews_profile_fingerprint_check CHECK ((profile_fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_previews_profile_revision_check CHECK ((profile_revision > 0)),
    CONSTRAINT analysis_previews_publication_epoch_check CHECK ((publication_epoch > 0)),
    CONSTRAINT analysis_previews_revision_check CHECK ((revision > 0)),
    CONSTRAINT analysis_previews_seal_check CHECK ((seal ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_previews_width_check CHECK ((width = ANY (ARRAY[240, 320, 400])))
);


--
-- Name: analysis_run_profiles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_run_profiles (
    run_id text NOT NULL,
    configuration_revision bigint NOT NULL,
    publication_epoch bigint NOT NULL,
    fingerprint text NOT NULL,
    profile jsonb NOT NULL,
    execution jsonb NOT NULL,
    CONSTRAINT analysis_run_profiles_configuration_revision_check CHECK ((configuration_revision > 0)),
    CONSTRAINT analysis_run_profiles_execution_check CHECK (((jsonb_typeof(execution) = 'object'::text) AND (octet_length((execution)::text) <= 32768))),
    CONSTRAINT analysis_run_profiles_fingerprint_check CHECK ((fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_run_profiles_profile_check CHECK (((jsonb_typeof(profile) = 'object'::text) AND (octet_length((profile)::text) <= 32768))),
    CONSTRAINT analysis_run_profiles_publication_epoch_check CHECK ((publication_epoch > 0))
);


--
-- Name: analysis_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_settings (
    id integer NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    publication_epoch bigint DEFAULT 1 NOT NULL,
    auto_publish_intros boolean DEFAULT true NOT NULL,
    preview_interval_seconds integer DEFAULT 10 NOT NULL,
    preview_quality integer DEFAULT 80 NOT NULL,
    max_source_bytes bigint DEFAULT '137438953472'::bigint NOT NULL,
    max_item_runtime_seconds integer DEFAULT 1200 NOT NULL,
    feature_cache_max_bytes bigint DEFAULT 134217728 NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    intro_skipper_options jsonb DEFAULT '{"AnalysisPercent": 25, "MaximumTimeSkip": 3.5, "InvertedIndexShift": 2, "AnalysisLengthLimit": 10, "MaximumIntroDuration": 120, "MinimumIntroDuration": 15, "MaximumFingerprintPointDifferences": 6}'::jsonb NOT NULL,
    CONSTRAINT analysis_settings_feature_cache_max_bytes_check CHECK (((feature_cache_max_bytes >= 1048576) AND (feature_cache_max_bytes <= 536870912))),
    CONSTRAINT analysis_settings_id_check CHECK ((id = 1)),
    CONSTRAINT analysis_settings_intro_skipper_options_check CHECK (((jsonb_typeof(intro_skipper_options) = 'object'::text) AND (octet_length((intro_skipper_options)::text) <= 4096) AND (intro_skipper_options ?& ARRAY['AnalysisPercent'::text, 'AnalysisLengthLimit'::text, 'MinimumIntroDuration'::text, 'MaximumIntroDuration'::text, 'MaximumFingerprintPointDifferences'::text, 'MaximumTimeSkip'::text, 'InvertedIndexShift'::text]) AND ((((((((intro_skipper_options - 'AnalysisPercent'::text) - 'AnalysisLengthLimit'::text) - 'MinimumIntroDuration'::text) - 'MaximumIntroDuration'::text) - 'MaximumFingerprintPointDifferences'::text) - 'MaximumTimeSkip'::text) - 'InvertedIndexShift'::text) = '{}'::jsonb) AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'AnalysisPercent'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'AnalysisPercent'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'AnalysisPercent'::text))::numeric >= (1)::numeric) AND (((intro_skipper_options ->> 'AnalysisPercent'::text))::numeric <= (50)::numeric))
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'AnalysisLengthLimit'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'AnalysisLengthLimit'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'AnalysisLengthLimit'::text))::numeric >= (1)::numeric) AND (((intro_skipper_options ->> 'AnalysisLengthLimit'::text))::numeric <= (10)::numeric))
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'MinimumIntroDuration'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'MinimumIntroDuration'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'MinimumIntroDuration'::text))::numeric >= (1)::numeric) AND (((intro_skipper_options ->> 'MinimumIntroDuration'::text))::numeric <= (600)::numeric))
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'MaximumIntroDuration'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'MaximumIntroDuration'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'MaximumIntroDuration'::text))::numeric >= (1)::numeric) AND (((intro_skipper_options ->> 'MaximumIntroDuration'::text))::numeric <= (600)::numeric))
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'MinimumIntroDuration'::text)) = 'number'::text) AND (jsonb_typeof((intro_skipper_options -> 'MaximumIntroDuration'::text)) = 'number'::text)) THEN (((intro_skipper_options ->> 'MaximumIntroDuration'::text))::numeric >= ((intro_skipper_options ->> 'MinimumIntroDuration'::text))::numeric)
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'MaximumFingerprintPointDifferences'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'MaximumFingerprintPointDifferences'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'MaximumFingerprintPointDifferences'::text))::numeric >= (0)::numeric) AND (((intro_skipper_options ->> 'MaximumFingerprintPointDifferences'::text))::numeric <= (32)::numeric))
    ELSE false
END AND
CASE
    WHEN (jsonb_typeof((intro_skipper_options -> 'MaximumTimeSkip'::text)) = 'number'::text) THEN ((((intro_skipper_options ->> 'MaximumTimeSkip'::text))::numeric >= (0)::numeric) AND (((intro_skipper_options ->> 'MaximumTimeSkip'::text))::numeric <= (30)::numeric))
    ELSE false
END AND
CASE
    WHEN ((jsonb_typeof((intro_skipper_options -> 'InvertedIndexShift'::text)) = 'number'::text) AND ((intro_skipper_options ->> 'InvertedIndexShift'::text) ~ '^[0-9]+$'::text)) THEN ((((intro_skipper_options ->> 'InvertedIndexShift'::text))::numeric >= (0)::numeric) AND (((intro_skipper_options ->> 'InvertedIndexShift'::text))::numeric <= (32)::numeric))
    ELSE false
END)),
    CONSTRAINT analysis_settings_max_item_runtime_seconds_check CHECK (((max_item_runtime_seconds >= 1) AND (max_item_runtime_seconds <= 7200))),
    CONSTRAINT analysis_settings_max_source_bytes_check CHECK (((max_source_bytes >= 1) AND (max_source_bytes <= '1099511627776'::bigint))),
    CONSTRAINT analysis_settings_preview_interval_seconds_check CHECK (((preview_interval_seconds >= 2) AND (preview_interval_seconds <= 120))),
    CONSTRAINT analysis_settings_preview_quality_check CHECK (((preview_quality >= 40) AND (preview_quality <= 95))),
    CONSTRAINT analysis_settings_publication_epoch_check CHECK ((publication_epoch > 0)),
    CONSTRAINT analysis_settings_revision_check CHECK ((revision > 0))
);


--
-- Name: analysis_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_work (
    child_id text NOT NULL,
    run_id text NOT NULL,
    task_key text NOT NULL,
    library_id text NOT NULL,
    scope_key text NOT NULL,
    cohort_revision text NOT NULL,
    force boolean NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT analysis_work_cohort_revision_check CHECK ((cohort_revision ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT analysis_work_reason_check CHECK ((reason = ANY (ARRAY[''::text, 'insufficient_cohort'::text, 'unsupported_item_type'::text, 'unsupported_hierarchy'::text]))),
    CONSTRAINT analysis_work_scope_key_check CHECK (((octet_length(scope_key) >= 1) AND (octet_length(scope_key) <= 256))),
    CONSTRAINT analysis_work_task_key_check CHECK ((task_key = ANY (ARRAY['media.intro_analysis'::text, 'media.preview_generation'::text, 'media.credits_analysis'::text])))
);


--
-- Name: analysis_work_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE analysis_work_sources (
    child_id text NOT NULL,
    item_id text NOT NULL,
    "position" integer NOT NULL,
    target boolean NOT NULL,
    library_id text NOT NULL,
    root_id text NOT NULL,
    series_id text NOT NULL,
    season_id text NOT NULL,
    episode_key text NOT NULL,
    item_type text NOT NULL,
    source_revision text NOT NULL,
    hierarchy_revision text NOT NULL,
    duration_ticks bigint NOT NULL,
    size bigint NOT NULL,
    manual_revision bigint NOT NULL,
    decision_revision bigint NOT NULL,
    preview_revision bigint NOT NULL,
    CONSTRAINT analysis_work_sources_decision_revision_check CHECK ((decision_revision >= 0)),
    CONSTRAINT analysis_work_sources_duration_ticks_check CHECK (((duration_ticks >= 1) AND (duration_ticks <= '432000000000'::bigint))),
    CONSTRAINT analysis_work_sources_episode_key_check CHECK ((octet_length(episode_key) <= 512)),
    CONSTRAINT analysis_work_sources_hierarchy_revision_check CHECK (((octet_length(hierarchy_revision) >= 1) AND (octet_length(hierarchy_revision) <= 256))),
    CONSTRAINT analysis_work_sources_item_type_check CHECK ((item_type = ANY (ARRAY['Movie'::text, 'Episode'::text, 'Video'::text]))),
    CONSTRAINT analysis_work_sources_manual_revision_check CHECK ((manual_revision >= 0)),
    CONSTRAINT analysis_work_sources_position_check CHECK ((("position" >= 0) AND ("position" <= 31))),
    CONSTRAINT analysis_work_sources_preview_revision_check CHECK ((preview_revision >= 0)),
    CONSTRAINT analysis_work_sources_size_check CHECK (((size >= 1) AND (size <= '1099511627776'::bigint))),
    CONSTRAINT analysis_work_sources_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 256)))
);


--
-- Name: application_key_clients; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE application_key_clients (
    id text NOT NULL,
    credential_id text NOT NULL,
    client_name text NOT NULL,
    device_id text NOT NULL,
    device_name text NOT NULL,
    client_version text NOT NULL,
    client_capabilities jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT application_key_clients_check CHECK ((id <> credential_id)),
    CONSTRAINT application_key_clients_client_capabilities_check CHECK ((jsonb_typeof(client_capabilities) = 'object'::text)),
    CONSTRAINT application_key_clients_client_capabilities_check1 CHECK ((octet_length((client_capabilities)::text) <= 131072)),
    CONSTRAINT application_key_clients_client_name_check CHECK ((octet_length(client_name) <= 256)),
    CONSTRAINT application_key_clients_client_version_check CHECK ((octet_length(client_version) <= 256)),
    CONSTRAINT application_key_clients_device_id_check CHECK ((octet_length(device_id) <= 256)),
    CONSTRAINT application_key_clients_device_name_check CHECK ((octet_length(device_name) <= 256))
);


--
-- Name: devices; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE devices (
    id bigint NOT NULL,
    reported_device_id text NOT NULL,
    reported_name text DEFAULT ''::text NOT NULL,
    custom_name text,
    app_name text DEFAULT ''::text NOT NULL,
    app_version text DEFAULT ''::text NOT NULL,
    last_user_id text,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    ip_address text DEFAULT ''::text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT devices_custom_name_check CHECK (((custom_name IS NULL) OR ((octet_length(custom_name) >= 1) AND (octet_length(custom_name) <= 256)))),
    CONSTRAINT devices_reported_device_id_check CHECK (((octet_length(reported_device_id) >= 1) AND (octet_length(reported_device_id) <= 256))),
    CONSTRAINT devices_revision_check CHECK ((revision > 0))
);


--
-- Name: devices_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE devices ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME devices_id_seq
    START WITH 2
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: application_key_devices; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE application_key_devices (
    id bigint DEFAULT nextval('devices_id_seq'::regclass) NOT NULL,
    reported_device_id text NOT NULL,
    reported_name text DEFAULT ''::text NOT NULL,
    custom_name text,
    app_name text DEFAULT ''::text NOT NULL,
    app_version text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    ip_address text DEFAULT ''::text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT application_key_devices_app_name_check CHECK ((octet_length(app_name) <= 256)),
    CONSTRAINT application_key_devices_app_version_check CHECK ((octet_length(app_version) <= 256)),
    CONSTRAINT application_key_devices_custom_name_check CHECK (((custom_name IS NULL) OR ((octet_length(custom_name) >= 1) AND (octet_length(custom_name) <= 256)))),
    CONSTRAINT application_key_devices_id_check CHECK ((id > 0)),
    CONSTRAINT application_key_devices_ip_address_check CHECK ((octet_length(ip_address) <= 256)),
    CONSTRAINT application_key_devices_reported_device_id_check CHECK ((octet_length(reported_device_id) <= 256)),
    CONSTRAINT application_key_devices_reported_name_check CHECK ((octet_length(reported_name) <= 256)),
    CONSTRAINT application_key_devices_revision_check CHECK ((revision > 0))
);


--
-- Name: application_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE application_keys (
    id bigint NOT NULL,
    credential_id text NOT NULL,
    secret_ciphertext bytea NOT NULL,
    created_by text,
    last_used_at timestamp with time zone,
    ip_address text DEFAULT ''::text NOT NULL,
    reported_device_numeric_id bigint DEFAULT 1 NOT NULL
);


--
-- Name: application_keys_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE application_keys ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME application_keys_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: artwork_images; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE artwork_images (
    state_id bigint NOT NULL,
    image_type text NOT NULL,
    image_index integer NOT NULL,
    content bytea NOT NULL,
    mime_type text NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    source_hash text NOT NULL,
    modified_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT artwork_images_check CHECK ((((width)::bigint * height) <= 26214400)),
    CONSTRAINT artwork_images_check1 CHECK (((image_type = ANY (ARRAY['Backdrop'::text, 'Screenshot'::text])) OR (image_index = 0))),
    CONSTRAINT artwork_images_content_check CHECK (((octet_length(content) >= 1) AND (octet_length(content) <= 20971520))),
    CONSTRAINT artwork_images_height_check CHECK (((height >= 1) AND (height <= 16384))),
    CONSTRAINT artwork_images_image_index_check CHECK (((image_index >= 0) AND (image_index <= 31))),
    CONSTRAINT artwork_images_image_type_check CHECK ((image_type = ANY (ARRAY['Primary'::text, 'Backdrop'::text, 'Thumb'::text, 'Banner'::text, 'Logo'::text, 'Art'::text, 'Disc'::text, 'Box'::text, 'BoxRear'::text, 'Menu'::text, 'Screenshot'::text]))),
    CONSTRAINT artwork_images_mime_type_check CHECK ((mime_type = ANY (ARRAY['image/jpeg'::text, 'image/png'::text, 'image/gif'::text]))),
    CONSTRAINT artwork_images_source_hash_check CHECK ((source_hash ~ '^[a-f0-9]{64}$'::text)),
    CONSTRAINT artwork_images_width_check CHECK (((width >= 1) AND (width <= 16384)))
);


--
-- Name: artwork_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE artwork_state (
    id bigint NOT NULL,
    item_id text,
    entity_id bigint,
    user_id text,
    revision bigint DEFAULT 0 NOT NULL,
    managed_types text[] DEFAULT '{}'::text[] NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT artwork_state_check CHECK ((num_nonnulls(item_id, entity_id, user_id) = 1)),
    CONSTRAINT artwork_state_check1 CHECK (((user_id IS NULL) OR (managed_types <@ ARRAY['Primary'::text]))),
    CONSTRAINT artwork_state_managed_types_check CHECK (((cardinality(managed_types) <= 11) AND (array_position(managed_types, NULL::text) IS NULL))),
    CONSTRAINT artwork_state_managed_types_check1 CHECK ((managed_types <@ ARRAY['Primary'::text, 'Backdrop'::text, 'Thumb'::text, 'Banner'::text, 'Logo'::text, 'Art'::text, 'Disc'::text, 'Box'::text, 'BoxRear'::text, 'Menu'::text, 'Screenshot'::text])),
    CONSTRAINT artwork_state_revision_check CHECK ((revision >= 0))
);


--
-- Name: artwork_state_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE artwork_state ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME artwork_state_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: audio_timing_ingest; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE audio_timing_ingest (
    item_id text NOT NULL,
    scan_job_id text NOT NULL,
    source_revision text NOT NULL,
    probe_version integer NOT NULL,
    completed_at timestamp with time zone,
    retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    queued_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL
);


--
-- Name: audio_waveform_queue; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE audio_waveform_queue (
    item_id text NOT NULL,
    operation_id text DEFAULT md5(((random())::text || (clock_timestamp())::text)) NOT NULL,
    requested_revision bigint DEFAULT 1 NOT NULL,
    completed_revision bigint DEFAULT 0 NOT NULL,
    claimed_revision bigint DEFAULT 0 NOT NULL,
    force boolean DEFAULT false NOT NULL,
    manual boolean DEFAULT false NOT NULL,
    actor_user_id text DEFAULT ''::text NOT NULL,
    actor_session_id text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    run_id text DEFAULT ''::text NOT NULL,
    child_id text DEFAULT ''::text NOT NULL,
    source_revision text DEFAULT ''::text NOT NULL,
    reused boolean DEFAULT false NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    requested_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT audio_waveform_queue_actor_session_id_check CHECK ((octet_length(actor_session_id) <= 128)),
    CONSTRAINT audio_waveform_queue_actor_user_id_check CHECK ((octet_length(actor_user_id) <= 128)),
    CONSTRAINT audio_waveform_queue_check CHECK (((completed_revision >= 0) AND (completed_revision <= requested_revision))),
    CONSTRAINT audio_waveform_queue_check1 CHECK (((claimed_revision >= 0) AND (claimed_revision <= requested_revision))),
    CONSTRAINT audio_waveform_queue_check2 CHECK (((state <> 'running'::text) OR ((run_id <> ''::text) AND (child_id <> ''::text) AND (claimed_revision > 0)))),
    CONSTRAINT audio_waveform_queue_check3 CHECK (((manual AND (actor_user_id <> ''::text) AND (actor_session_id <> ''::text)) OR ((NOT manual) AND (actor_user_id = ''::text) AND (actor_session_id = ''::text)))),
    CONSTRAINT audio_waveform_queue_check4 CHECK (((NOT force) OR manual)),
    CONSTRAINT audio_waveform_queue_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT audio_waveform_queue_operation_id_check CHECK ((operation_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT audio_waveform_queue_requested_revision_check CHECK ((requested_revision > 0)),
    CONSTRAINT audio_waveform_queue_source_revision_check CHECK ((octet_length(source_revision) <= 256)),
    CONSTRAINT audio_waveform_queue_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'running'::text, 'ready'::text, 'failed'::text, 'cancelled'::text])))
);


--
-- Name: audio_waveform_requests; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE audio_waveform_requests (
    request_id text NOT NULL,
    fingerprint text NOT NULL,
    queued bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT audio_waveform_requests_fingerprint_check CHECK ((fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT audio_waveform_requests_queued_check CHECK ((queued >= 0)),
    CONSTRAINT audio_waveform_requests_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128)))
);


--
-- Name: background_preview_queue; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE background_preview_queue (
    item_id text NOT NULL,
    operation_id text DEFAULT md5(((random())::text || (clock_timestamp())::text)) NOT NULL,
    requested_revision bigint DEFAULT 1 NOT NULL,
    completed_revision bigint DEFAULT 0 NOT NULL,
    claimed_revision bigint DEFAULT 0 NOT NULL,
    force boolean DEFAULT false NOT NULL,
    manual boolean DEFAULT false NOT NULL,
    actor_user_id text DEFAULT ''::text NOT NULL,
    actor_session_id text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    run_id text DEFAULT ''::text NOT NULL,
    child_id text DEFAULT ''::text NOT NULL,
    source_revision text DEFAULT ''::text NOT NULL,
    reused boolean DEFAULT false NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    requested_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT background_preview_queue_actor_session_id_check CHECK ((octet_length(actor_session_id) <= 128)),
    CONSTRAINT background_preview_queue_actor_user_id_check CHECK ((octet_length(actor_user_id) <= 128)),
    CONSTRAINT background_preview_queue_check CHECK (((completed_revision >= 0) AND (completed_revision <= requested_revision))),
    CONSTRAINT background_preview_queue_check1 CHECK (((claimed_revision >= 0) AND (claimed_revision <= requested_revision))),
    CONSTRAINT background_preview_queue_check2 CHECK (((state <> 'running'::text) OR ((run_id <> ''::text) AND (child_id <> ''::text) AND (claimed_revision > 0)))),
    CONSTRAINT background_preview_queue_check3 CHECK (((manual AND (actor_user_id <> ''::text) AND (actor_session_id <> ''::text)) OR ((NOT manual) AND (actor_user_id = ''::text) AND (actor_session_id = ''::text)))),
    CONSTRAINT background_preview_queue_check4 CHECK (((NOT force) OR manual)),
    CONSTRAINT background_preview_queue_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT background_preview_queue_operation_id_check CHECK ((operation_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT background_preview_queue_requested_revision_check CHECK ((requested_revision > 0)),
    CONSTRAINT background_preview_queue_source_revision_check CHECK ((octet_length(source_revision) <= 256)),
    CONSTRAINT background_preview_queue_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'running'::text, 'ready'::text, 'failed'::text, 'cancelled'::text])))
);


--
-- Name: background_preview_requests; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE background_preview_requests (
    request_id text NOT NULL,
    fingerprint text NOT NULL,
    queued bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT background_preview_requests_fingerprint_check CHECK ((fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT background_preview_requests_queued_check CHECK ((queued >= 0)),
    CONSTRAINT background_preview_requests_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128)))
);


--
-- Name: background_preview_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE background_preview_settings (
    id integer NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    duration_seconds integer DEFAULT 25 NOT NULL,
    max_width integer DEFAULT 1280 NOT NULL,
    video_bitrate integer DEFAULT 1500000 NOT NULL,
    max_item_runtime_seconds integer DEFAULT 1200 NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT background_preview_settings_duration_seconds_check CHECK (((duration_seconds >= 5) AND (duration_seconds <= 60))),
    CONSTRAINT background_preview_settings_id_check CHECK ((id = 1)),
    CONSTRAINT background_preview_settings_max_item_runtime_seconds_check CHECK (((max_item_runtime_seconds >= 30) AND (max_item_runtime_seconds <= 7200))),
    CONSTRAINT background_preview_settings_max_width_check CHECK ((max_width = ANY (ARRAY[640, 960, 1280, 1920]))),
    CONSTRAINT background_preview_settings_revision_check CHECK ((revision > 0)),
    CONSTRAINT background_preview_settings_video_bitrate_check CHECK (((video_bitrate >= 250000) AND (video_bitrate <= 8000000)))
);


--
-- Name: backup_policy; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE backup_policy (
    id integer NOT NULL,
    keep_count integer DEFAULT 7 NOT NULL,
    include_images boolean DEFAULT true NOT NULL,
    configured_kind text DEFAULT 'daily'::text NOT NULL,
    configured_day_of_week smallint,
    configured_time_of_day_ticks bigint DEFAULT '108000000000'::bigint NOT NULL,
    configured_timezone text DEFAULT 'UTC'::text NOT NULL,
    secret_generation bigint DEFAULT 1 NOT NULL,
    passphrase_ciphertext bytea,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT backup_policy_check CHECK (((configured_kind = 'weekly'::text) = (configured_day_of_week IS NOT NULL))),
    CONSTRAINT backup_policy_configured_day_of_week_check CHECK (((configured_day_of_week >= 0) AND (configured_day_of_week <= 6))),
    CONSTRAINT backup_policy_configured_kind_check CHECK ((configured_kind = ANY (ARRAY['daily'::text, 'weekly'::text]))),
    CONSTRAINT backup_policy_configured_time_of_day_ticks_check CHECK (((configured_time_of_day_ticks >= 0) AND (configured_time_of_day_ticks < '864000000000'::bigint) AND ((configured_time_of_day_ticks % (600000000)::bigint) = 0))),
    CONSTRAINT backup_policy_configured_timezone_check CHECK (((octet_length(configured_timezone) >= 1) AND (octet_length(configured_timezone) <= 128))),
    CONSTRAINT backup_policy_id_check CHECK ((id = 1)),
    CONSTRAINT backup_policy_keep_count_check CHECK (((keep_count >= 1) AND (keep_count <= 30))),
    CONSTRAINT backup_policy_passphrase_ciphertext_check CHECK (((octet_length(passphrase_ciphertext) >= 44) AND (octet_length(passphrase_ciphertext) <= 1056))),
    CONSTRAINT backup_policy_secret_generation_check CHECK ((secret_generation > 0))
);


--
-- Name: backup_policy_runs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE backup_policy_runs (
    run_id text NOT NULL,
    backup_id text NOT NULL,
    deployment_id text NOT NULL,
    policy_revision bigint NOT NULL,
    include_images boolean NOT NULL,
    state text NOT NULL,
    sha256 text DEFAULT ''::text NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT backup_policy_runs_backup_id_check CHECK ((backup_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT backup_policy_runs_check CHECK (((state <> ALL (ARRAY['publishing'::text, 'completed'::text, 'deleting'::text, 'deleted'::text])) OR (sha256 <> ''::text))),
    CONSTRAINT backup_policy_runs_deployment_id_check CHECK (((octet_length(deployment_id) >= 1) AND (octet_length(deployment_id) <= 128))),
    CONSTRAINT backup_policy_runs_error_code_check CHECK ((octet_length(error_code) <= 64)),
    CONSTRAINT backup_policy_runs_policy_revision_check CHECK ((policy_revision > 0)),
    CONSTRAINT backup_policy_runs_run_id_check CHECK ((run_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT backup_policy_runs_sha256_check CHECK (((sha256 = ''::text) OR (sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT backup_policy_runs_state_check CHECK ((state = ANY (ARRAY['running'::text, 'publishing'::text, 'completed'::text, 'failed'::text, 'interrupted'::text, 'deleting'::text, 'deleted'::text, 'restored'::text])))
);


--
-- Name: backup_publication_receipts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE backup_publication_receipts (
    backup_id text NOT NULL,
    sha256 text NOT NULL,
    size_bytes bigint NOT NULL,
    observation_fingerprint text NOT NULL,
    activity_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT backup_publication_receipts_activity_id_check CHECK ((activity_id > 0)),
    CONSTRAINT backup_publication_receipts_backup_id_check CHECK ((backup_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT backup_publication_receipts_observation_fingerprint_check CHECK ((observation_fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT backup_publication_receipts_sha256_check CHECK ((sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT backup_publication_receipts_size_bytes_check CHECK ((size_bytes > 0))
);


--
-- Name: catalog_entities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE catalog_entities (
    id bigint NOT NULL,
    kind text NOT NULL,
    name text NOT NULL,
    normalized_name text GENERATED ALWAYS AS (lower(btrim(name))) STORED,
    normalized_hash bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT catalog_entities_check CHECK ((normalized_hash = sha256(convert_to(lower(btrim(name)), 'UTF8'::name)))),
    CONSTRAINT catalog_entities_kind_check CHECK ((kind = ANY (ARRAY['Genre'::text, 'Tag'::text, 'Studio'::text, 'Person'::text, 'MusicArtist'::text]))),
    CONSTRAINT catalog_entities_name_check CHECK ((btrim(name) <> ''::text)),
    CONSTRAINT catalog_entities_normalized_hash_check CHECK ((octet_length(normalized_hash) = 32))
);


--
-- Name: catalog_entities_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE catalog_entities ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME catalog_entities_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: client_playback_references; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE client_playback_references (
    user_id text,
    auth_session_id text NOT NULL,
    device_id text NOT NULL,
    client_nonce text NOT NULL,
    play_session_id text,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    application_client_id text,
    CONSTRAINT client_playback_references_client_nonce_check CHECK ((((octet_length(client_nonce) >= 1) AND (octet_length(client_nonce) <= 256)) AND (btrim(client_nonce) <> ''::text) AND (client_nonce !~ '[[:cntrl:]]'::text) AND ("left"(client_nonce, 5) <> 'play_'::text))),
    CONSTRAINT client_playback_references_device_id_check CHECK ((octet_length(device_id) <= 256))
);


--
-- Name: display_preferences; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE display_preferences (
    user_id text NOT NULL,
    client text NOT NULL,
    preferences_id text NOT NULL,
    preferences jsonb DEFAULT '{}'::jsonb NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT display_preferences_client_check CHECK (((octet_length(client) >= 1) AND (octet_length(client) <= 256))),
    CONSTRAINT display_preferences_preferences_check CHECK (((jsonb_typeof(preferences) = 'object'::text) AND (octet_length((preferences)::text) <= 131072))),
    CONSTRAINT display_preferences_preferences_id_check CHECK (((octet_length(preferences_id) >= 1) AND (octet_length(preferences_id) <= 256))),
    CONSTRAINT display_preferences_revision_check CHECK ((revision > 0))
);


--
-- Name: dolby_vision_verifications; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE dolby_vision_verifications (
    item_id text NOT NULL,
    stream_index integer NOT NULL,
    scan_job_id text NOT NULL,
    source_revision text NOT NULL,
    verifier_version integer NOT NULL,
    tool_identity text NOT NULL,
    evidence jsonb,
    attempts smallint DEFAULT 0 NOT NULL,
    retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    verified_at timestamp with time zone,
    CONSTRAINT dolby_vision_verifications_attempts_check CHECK (((attempts >= 0) AND (attempts <= 3))),
    CONSTRAINT dolby_vision_verifications_evidence_check CHECK (
CASE
    WHEN (evidence IS NULL) THEN true
    WHEN (jsonb_typeof(evidence) <> 'object'::text) THEN false
    ELSE ((octet_length((evidence)::text) <= 2048) AND ((evidence - ARRAY['StreamIndex'::text, 'Verified'::text, 'Profile'::text, 'ResidualMixed'::text, 'ResidualDisabled'::text, 'FrameCount'::text, 'InBandParameterSets'::text, 'Reason'::text]) = '{}'::jsonb) AND (((jsonb_typeof((evidence -> 'StreamIndex'::text)) = 'number'::text) AND ((evidence ->> 'StreamIndex'::text) = (stream_index)::text)) IS TRUE) AND ((NOT (evidence ? 'Verified'::text)) OR (jsonb_typeof((evidence -> 'Verified'::text)) = 'boolean'::text)) AND ((NOT (evidence ? 'Profile'::text)) OR ((jsonb_typeof((evidence -> 'Profile'::text)) = 'number'::text) AND ((evidence ->> 'Profile'::text) = ANY (ARRAY['0'::text, '4'::text, '5'::text, '7'::text, '8'::text])))) AND ((NOT (evidence ? 'ResidualMixed'::text)) OR (jsonb_typeof((evidence -> 'ResidualMixed'::text)) = 'boolean'::text)) AND ((NOT (evidence ? 'ResidualDisabled'::text)) OR (jsonb_typeof((evidence -> 'ResidualDisabled'::text)) = 'boolean'::text)) AND ((NOT (evidence ? 'FrameCount'::text)) OR ((jsonb_typeof((evidence -> 'FrameCount'::text)) = 'number'::text) AND ((evidence ->> 'FrameCount'::text) ~ '^(0|[1-9][0-9]{0,18})$'::text) AND ((evidence -> 'FrameCount'::text) <= to_jsonb('9223372036854775807'::bigint)))) AND ((NOT (evidence ? 'InBandParameterSets'::text)) OR (jsonb_typeof((evidence -> 'InBandParameterSets'::text)) = 'boolean'::text)) AND ((NOT (evidence ? 'Reason'::text)) OR ((jsonb_typeof((evidence -> 'Reason'::text)) = 'string'::text) AND ((evidence ->> 'Reason'::text) = ANY (ARRAY[''::text, 'unsupported_configuration'::text, 'scan_output_limit'::text, 'scan_timeout'::text, 'scan_failed'::text, 'decoder_error'::text, 'invalid_scan'::text, 'no_frames'::text, 'rpu_metadata_missing'::text, 'residual_flag_unknown'::text, 'residual_enabled'::text, 'residual_mixed'::text, 'rpu_profile_mixed'::text])))) AND ((NOT (evidence @> '{"Verified": true}'::jsonb)) OR (((evidence -> 'FrameCount'::text) > '0'::jsonb) IS TRUE)))
END),
    CONSTRAINT dolby_vision_verifications_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 128))),
    CONSTRAINT dolby_vision_verifications_state_check CHECK ((((evidence IS NULL) = (retry_at < 'infinity'::timestamp with time zone)) AND ((verified_at IS NOT NULL) = COALESCE((evidence @> '{"Verified": true}'::jsonb), false)) AND ((verified_at IS NULL) OR isfinite(verified_at)))),
    CONSTRAINT dolby_vision_verifications_stream_index_check CHECK ((stream_index >= 0)),
    CONSTRAINT dolby_vision_verifications_tool_identity_check CHECK ((octet_length(tool_identity) <= 512)),
    CONSTRAINT dolby_vision_verifications_verifier_version_check CHECK ((verifier_version > 0))
);


--
-- Name: encoding_jobs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE encoding_jobs (
    id text NOT NULL,
    user_id text,
    auth_session_id text NOT NULL,
    device_id text NOT NULL,
    play_session_id text NOT NULL,
    item_id text NOT NULL,
    media_source_id text NOT NULL,
    source_stamp text NOT NULL,
    plan jsonb NOT NULL,
    state text NOT NULL,
    output_bytes bigint DEFAULT 0 NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    last_access_at timestamp with time zone NOT NULL,
    application_client_id text,
    CONSTRAINT encoding_jobs_check CHECK (((updated_at >= created_at) AND (updated_at < '10000-01-01 08:00:00+08'::timestamp with time zone))),
    CONSTRAINT encoding_jobs_check1 CHECK (((last_access_at >= created_at) AND (last_access_at < '10000-01-01 08:00:00+08'::timestamp with time zone))),
    CONSTRAINT encoding_jobs_created_at_check CHECK (((created_at >= '0001-01-01 08:05:43+08:05:43'::timestamp with time zone) AND (created_at < '10000-01-01 08:00:00+08'::timestamp with time zone))),
    CONSTRAINT encoding_jobs_device_id_check CHECK ((octet_length(device_id) <= 256)),
    CONSTRAINT encoding_jobs_error_code_check CHECK (((error_code = ''::text) OR (error_code ~ '^[a-z][a-z0-9_]{0,63}$'::text))),
    CONSTRAINT encoding_jobs_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT encoding_jobs_media_source_id_check CHECK (((octet_length(media_source_id) >= 1) AND (octet_length(media_source_id) <= 256))),
    CONSTRAINT encoding_jobs_output_bytes_check CHECK ((output_bytes >= 0)),
    CONSTRAINT encoding_jobs_plan_check CHECK (((jsonb_typeof(plan) = 'object'::text) AND (octet_length((plan)::text) <= 131072))),
    CONSTRAINT encoding_jobs_source_stamp_check CHECK (((octet_length(source_stamp) >= 1) AND (octet_length(source_stamp) <= 256))),
    CONSTRAINT encoding_jobs_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'completed'::text, 'failed'::text, 'cancelled'::text, 'interrupted'::text])))
);


--
-- Name: entity_user_data; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE entity_user_data (
    user_id text NOT NULL,
    entity_id bigint NOT NULL,
    playback_position_ticks bigint DEFAULT 0 NOT NULL,
    play_count integer DEFAULT 0 NOT NULL,
    is_favorite boolean DEFAULT false NOT NULL,
    played boolean DEFAULT false NOT NULL,
    last_played_at timestamp with time zone,
    rating double precision,
    likes boolean,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT entity_user_data_play_count_check CHECK ((play_count >= 0)),
    CONSTRAINT entity_user_data_playback_position_ticks_check CHECK ((playback_position_ticks = 0)),
    CONSTRAINT entity_user_data_rating_check CHECK ((((rating >= (0)::double precision) AND (rating <= (10)::double precision)) AND (rating <> 'NaN'::double precision)))
);


--
-- Name: episode_roster_imports; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE episode_roster_imports (
    series_id text NOT NULL,
    revision bigint NOT NULL,
    action text NOT NULL,
    source_key text NOT NULL,
    source_label text NOT NULL,
    source_revision text NOT NULL,
    parser_version integer NOT NULL,
    payload bytea NOT NULL,
    payload_sha256 text NOT NULL,
    actor_id text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT episode_roster_imports_action_check CHECK ((action = ANY (ARRAY['replace'::text, 'withdraw'::text]))),
    CONSTRAINT episode_roster_imports_actor_id_check CHECK (((octet_length(actor_id) >= 1) AND (octet_length(actor_id) <= 256))),
    CONSTRAINT episode_roster_imports_parser_version_check CHECK ((parser_version = 1)),
    CONSTRAINT episode_roster_imports_payload_check CHECK (((octet_length(payload) >= 1) AND (octet_length(payload) <= 524288))),
    CONSTRAINT episode_roster_imports_payload_sha256_check CHECK ((payload_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT episode_roster_imports_revision_check CHECK ((revision > 0)),
    CONSTRAINT episode_roster_imports_source_key_check CHECK (((octet_length(source_key) >= 1) AND (octet_length(source_key) <= 128))),
    CONSTRAINT episode_roster_imports_source_label_check CHECK ((octet_length(source_label) <= 256)),
    CONSTRAINT episode_roster_imports_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 128)))
);


--
-- Name: expected_episodes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE expected_episodes (
    id text NOT NULL,
    series_id text NOT NULL,
    source_key text NOT NULL,
    entry_key text NOT NULL,
    season_number integer NOT NULL,
    episode_number integer NOT NULL,
    name text NOT NULL,
    premiere_date date,
    active boolean NOT NULL,
    import_revision bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    retired_at timestamp with time zone,
    CONSTRAINT expected_episodes_check CHECK ((active = (retired_at IS NULL))),
    CONSTRAINT expected_episodes_entry_key_check CHECK (((octet_length(entry_key) >= 1) AND (octet_length(entry_key) <= 128))),
    CONSTRAINT expected_episodes_episode_number_check CHECK (((episode_number >= 0) AND (episode_number <= 9999))),
    CONSTRAINT expected_episodes_id_check CHECK ((id ~ '^missing-[0-9a-f]{32}$'::text)),
    CONSTRAINT expected_episodes_name_check CHECK ((octet_length(name) <= 512)),
    CONSTRAINT expected_episodes_premiere_date_check CHECK (((premiere_date >= '0001-01-01'::date) AND (premiere_date <= '9999-12-31'::date))),
    CONSTRAINT expected_episodes_season_number_check CHECK (((season_number >= 0) AND (season_number <= 9999))),
    CONSTRAINT expected_episodes_source_key_check CHECK (((octet_length(source_key) >= 1) AND (octet_length(source_key) <= 128)))
);


--
-- Name: extra_reserved_paths; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE extra_reserved_paths (
    root_id text NOT NULL,
    relative_path text NOT NULL COLLATE pg_catalog."C",
    is_directory boolean NOT NULL,
    CONSTRAINT extra_reserved_paths_canonical_check CHECK (((relative_path <> ''::text) AND (POSITION((chr(92)) IN (relative_path)) = 0) AND (NOT (string_to_array(relative_path, '/'::text) && ARRAY[''::text, '.'::text, '..'::text]))))
);


--
-- Name: item_background_preview_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_background_preview_settings (
    item_id text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    manual_start_ticks bigint,
    updated_by text,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT item_background_preview_settings_manual_start_ticks_check CHECK ((manual_start_ticks >= 0)),
    CONSTRAINT item_background_preview_settings_revision_check CHECK ((revision > 0))
);


--
-- Name: item_bitmap_subtitles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_bitmap_subtitles (
    item_id text NOT NULL,
    root_id text NOT NULL,
    stream_index integer NOT NULL,
    active boolean DEFAULT true NOT NULL,
    relative_path text NOT NULL,
    source_stream_index integer NOT NULL,
    format text NOT NULL,
    codec text NOT NULL,
    source_hash text NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    is_forced boolean DEFAULT false NOT NULL,
    is_hearing_impaired boolean DEFAULT false NOT NULL,
    components jsonb NOT NULL,
    CONSTRAINT item_bitmap_subtitles_check CHECK ((((format = 'sup'::text) AND (codec = 'hdmv_pgs_subtitle'::text) AND (source_stream_index = 0) AND (jsonb_array_length(components) = 1)) OR ((format = 'vobsub'::text) AND (codec = 'dvd_subtitle'::text) AND (jsonb_array_length(components) = 2)))),
    CONSTRAINT item_bitmap_subtitles_codec_check CHECK ((codec = ANY (ARRAY['hdmv_pgs_subtitle'::text, 'dvd_subtitle'::text]))),
    CONSTRAINT item_bitmap_subtitles_components_check CHECK ((jsonb_typeof(components) = 'array'::text)),
    CONSTRAINT item_bitmap_subtitles_format_check CHECK ((format = ANY (ARRAY['sup'::text, 'vobsub'::text]))),
    CONSTRAINT item_bitmap_subtitles_language_check CHECK ((octet_length(language) <= 32)),
    CONSTRAINT item_bitmap_subtitles_relative_path_check CHECK (((relative_path <> ''::text) AND (relative_path !~~ '/%'::text) AND (POSITION((chr(92)) IN (relative_path)) = 0) AND (relative_path !~ '(^|/)[.][.](/|$)'::text))),
    CONSTRAINT item_bitmap_subtitles_source_hash_check CHECK ((source_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT item_bitmap_subtitles_source_stream_index_check CHECK (((source_stream_index >= 0) AND (source_stream_index <= 31))),
    CONSTRAINT item_bitmap_subtitles_stream_index_check CHECK (((stream_index >= 0) AND (stream_index <= 2147483647))),
    CONSTRAINT item_bitmap_subtitles_title_check CHECK ((octet_length(title) <= 512))
);


--
-- Name: item_credits_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_credits_state (
    item_id text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    source_revision text DEFAULT ''::text NOT NULL,
    start_ticks bigint,
    provenance text DEFAULT ''::text NOT NULL,
    last_edited_by text,
    last_edited_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT item_credits_state_check CHECK ((((start_ticks IS NULL) AND (source_revision = ''::text) AND (provenance = ''::text)) OR ((start_ticks IS NOT NULL) AND (start_ticks >= 0) AND (source_revision <> ''::text) AND (provenance = ANY (ARRAY['Manual'::text, 'Import'::text]))))),
    CONSTRAINT item_credits_state_revision_check CHECK ((revision > 0))
);


--
-- Name: item_embedded_artwork; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_embedded_artwork (
    item_id text NOT NULL,
    source_revision text NOT NULL,
    probe_version integer NOT NULL,
    extraction_version integer NOT NULL,
    status text NOT NULL,
    failure_code text DEFAULT ''::text NOT NULL,
    stream_index integer,
    picture_type text,
    source_hash text,
    mime_type text,
    width integer,
    height integer,
    content bytea,
    inspected_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT item_embedded_artwork_check CHECK ((((status = 'ready'::text) AND (failure_code = ''::text) AND (stream_index IS NOT NULL) AND ((stream_index >= 0) AND (stream_index <= 4095)) AND (picture_type IS NOT NULL) AND (picture_type = ANY (ARRAY['Front'::text, 'Other'::text, 'Back'::text])) AND (source_hash IS NOT NULL) AND (source_hash ~ '^[0-9a-f]{64}$'::text) AND (mime_type IS NOT NULL) AND (mime_type = ANY (ARRAY['image/jpeg'::text, 'image/png'::text, 'image/gif'::text])) AND (width IS NOT NULL) AND ((width >= 1) AND (width <= 16384)) AND (height IS NOT NULL) AND ((height >= 1) AND (height <= 16384)) AND (((width)::bigint * height) <= 26214400) AND (content IS NOT NULL) AND ((octet_length(content) >= 1) AND (octet_length(content) <= 20971520))) OR ((status = ANY (ARRAY['none'::text, 'failed'::text])) AND (stream_index IS NULL) AND (picture_type IS NULL) AND (source_hash IS NULL) AND (mime_type IS NULL) AND (width IS NULL) AND (height IS NULL) AND (content IS NULL) AND (((status = 'none'::text) AND (failure_code = ''::text)) OR ((status = 'failed'::text) AND (failure_code <> ''::text)))))),
    CONSTRAINT item_embedded_artwork_extraction_version_check CHECK ((extraction_version > 0)),
    CONSTRAINT item_embedded_artwork_failure_code_check CHECK ((failure_code = ANY (ARRAY[''::text, 'extraction_failed'::text, 'cache_full'::text]))),
    CONSTRAINT item_embedded_artwork_probe_version_check CHECK ((probe_version > 0)),
    CONSTRAINT item_embedded_artwork_source_revision_check CHECK ((source_revision ~ '^embedded-source-v1-[0-9a-f]{32}$'::text)),
    CONSTRAINT item_embedded_artwork_status_check CHECK ((status = ANY (ARRAY['ready'::text, 'none'::text, 'failed'::text])))
);


--
-- Name: item_entities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_entities (
    item_id text NOT NULL,
    entity_id bigint NOT NULL,
    "position" integer NOT NULL,
    display_name text NOT NULL,
    role text DEFAULT ''::text NOT NULL,
    credit_type text DEFAULT ''::text NOT NULL,
    sort_order integer,
    credit_group smallint DEFAULT 0 NOT NULL,
    CONSTRAINT item_entities_credit_group_check CHECK ((credit_group = ANY (ARRAY[0, 1, 2]))),
    CONSTRAINT item_entities_position_check CHECK (("position" > 0)),
    CONSTRAINT item_entities_sort_order_check CHECK ((sort_order >= 0))
);


--
-- Name: item_extra_resources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_extra_resources (
    resource_item_id text NOT NULL,
    owner_item_id text NOT NULL,
    kind text NOT NULL,
    active boolean NOT NULL,
    CONSTRAINT item_extra_resources_distinct_owner_check CHECK ((resource_item_id <> owner_item_id)),
    CONSTRAINT item_extra_resources_kind_check CHECK ((kind = ANY (ARRAY['clip'::text, 'deleted_scene'::text, 'trailer'::text])))
);


--
-- Name: item_images; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_images (
    item_id text NOT NULL,
    root_id text NOT NULL,
    image_type text NOT NULL,
    image_index integer NOT NULL,
    relative_path text NOT NULL,
    file_identity text NOT NULL,
    source_hash text NOT NULL,
    file_size bigint NOT NULL,
    modified_at timestamp with time zone NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    mime_type text NOT NULL,
    CONSTRAINT item_images_check CHECK (((image_type = 'Backdrop'::text) OR (image_index = 0))),
    CONSTRAINT item_images_check1 CHECK ((((width)::bigint * (height)::bigint) <= 26214400)),
    CONSTRAINT item_images_file_size_check CHECK (((file_size >= 0) AND (file_size <= 20971520))),
    CONSTRAINT item_images_height_check CHECK (((height >= 1) AND (height <= 16384))),
    CONSTRAINT item_images_image_index_check CHECK (((image_index >= 0) AND (image_index <= 31))),
    CONSTRAINT item_images_image_type_check CHECK ((image_type = ANY (ARRAY['Primary'::text, 'Backdrop'::text, 'Thumb'::text, 'Banner'::text, 'Logo'::text, 'Art'::text]))),
    CONSTRAINT item_images_mime_type_check CHECK ((mime_type = ANY (ARRAY['image/jpeg'::text, 'image/png'::text, 'image/gif'::text]))),
    CONSTRAINT item_images_relative_path_check CHECK (((relative_path <> ''::text) AND (relative_path !~~ '/%'::text) AND (POSITION((chr(92)) IN (relative_path)) = 0) AND (relative_path !~ '(^|/)[.][.](/|$)'::text))),
    CONSTRAINT item_images_source_hash_check CHECK ((source_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT item_images_width_check CHECK (((width >= 1) AND (width <= 16384)))
);


--
-- Name: item_intro_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_intro_state (
    item_id text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    source_revision text DEFAULT ''::text NOT NULL,
    start_ticks bigint,
    end_ticks bigint,
    provenance text DEFAULT ''::text NOT NULL,
    last_edited_by text,
    last_edited_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT item_intro_state_check CHECK ((((start_ticks IS NULL) AND (end_ticks IS NULL) AND (source_revision = ''::text) AND (provenance = ''::text)) OR ((start_ticks IS NOT NULL) AND (end_ticks IS NOT NULL) AND (start_ticks >= 0) AND (end_ticks > start_ticks) AND (source_revision <> ''::text) AND (provenance = ANY (ARRAY['Manual'::text, 'Import'::text]))))),
    CONSTRAINT item_intro_state_revision_check CHECK ((revision > 0))
);


--
-- Name: item_metadata_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_metadata_state (
    item_id text NOT NULL,
    automatic jsonb NOT NULL,
    source_key jsonb NOT NULL,
    overrides jsonb DEFAULT '{}'::jsonb NOT NULL,
    locked_values jsonb DEFAULT '{}'::jsonb NOT NULL,
    effective jsonb,
    revision bigint DEFAULT 1 NOT NULL,
    last_edited_by text,
    last_edited_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    music_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    online_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    online_type text DEFAULT ''::text NOT NULL,
    online_base jsonb,
    automatic_sort_name_explicit boolean DEFAULT false NOT NULL,
    CONSTRAINT item_metadata_state_automatic_check CHECK ((jsonb_typeof(automatic) = 'object'::text)),
    CONSTRAINT item_metadata_state_locked_values_check CHECK ((jsonb_typeof(locked_values) = 'object'::text)),
    CONSTRAINT item_metadata_state_music_source_check CHECK ((jsonb_typeof(music_source) = 'object'::text)),
    CONSTRAINT item_metadata_state_online_base_check CHECK (((online_base IS NULL) OR (jsonb_typeof(online_base) = 'object'::text))),
    CONSTRAINT item_metadata_state_online_source_check CHECK ((jsonb_typeof(online_source) = 'object'::text)),
    CONSTRAINT item_metadata_state_online_type_check CHECK ((length(online_type) <= 64)),
    CONSTRAINT item_metadata_state_overrides_check CHECK ((jsonb_typeof(overrides) = 'object'::text)),
    CONSTRAINT item_metadata_state_revision_check CHECK ((revision > 0)),
    CONSTRAINT item_metadata_state_source_key_check CHECK ((jsonb_typeof(source_key) = 'object'::text))
);


--
-- Name: item_owned_subtitles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_owned_subtitles (
    item_id text NOT NULL,
    root_id text NOT NULL,
    stream_index integer NOT NULL,
    operation_id text,
    source_revision text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    codec text NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    is_forced boolean DEFAULT false NOT NULL,
    is_hearing_impaired boolean DEFAULT false NOT NULL,
    content bytea NOT NULL,
    content_sha256 text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    retired_at timestamp with time zone,
    CONSTRAINT item_owned_subtitles_codec_check CHECK ((codec = ANY (ARRAY['srt'::text, 'vtt'::text]))),
    CONSTRAINT item_owned_subtitles_content_check CHECK (((octet_length(content) >= 1) AND (octet_length(content) <= 8388608))),
    CONSTRAINT item_owned_subtitles_content_sha256_check CHECK ((content_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT item_owned_subtitles_language_check CHECK ((octet_length(language) <= 128)),
    CONSTRAINT item_owned_subtitles_source_revision_check CHECK ((octet_length(source_revision) <= 256)),
    CONSTRAINT item_owned_subtitles_stream_index_check CHECK (((stream_index >= 0) AND (stream_index <= 2147483647))),
    CONSTRAINT item_owned_subtitles_title_check CHECK ((octet_length(title) <= 1024))
);


--
-- Name: item_provider_images; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_provider_images (
    item_id text NOT NULL,
    image_type text NOT NULL,
    image_index integer NOT NULL,
    provider text NOT NULL,
    provider_id text NOT NULL,
    image_id text NOT NULL,
    content bytea NOT NULL,
    mime_type text NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    source_hash text NOT NULL,
    fetched_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT item_provider_images_check CHECK ((((width)::bigint * height) <= 26214400)),
    CONSTRAINT item_provider_images_check1 CHECK (((image_type = 'Backdrop'::text) OR (image_index = 0))),
    CONSTRAINT item_provider_images_content_check CHECK (((octet_length(content) >= 1) AND (octet_length(content) <= 20971520))),
    CONSTRAINT item_provider_images_height_check CHECK (((height >= 1) AND (height <= 16384))),
    CONSTRAINT item_provider_images_image_id_check CHECK (((length(image_id) >= 1) AND (length(image_id) <= 256))),
    CONSTRAINT item_provider_images_image_index_check CHECK (((image_index >= 0) AND (image_index <= 31))),
    CONSTRAINT item_provider_images_image_type_check CHECK ((image_type = ANY (ARRAY['Primary'::text, 'Backdrop'::text, 'Thumb'::text, 'Banner'::text, 'Logo'::text, 'Art'::text]))),
    CONSTRAINT item_provider_images_mime_type_check CHECK ((mime_type = ANY (ARRAY['image/jpeg'::text, 'image/png'::text, 'image/gif'::text]))),
    CONSTRAINT item_provider_images_provider_check CHECK ((provider = 'tmdb'::text)),
    CONSTRAINT item_provider_images_provider_id_check CHECK (((length(provider_id) >= 1) AND (length(provider_id) <= 256))),
    CONSTRAINT item_provider_images_source_hash_check CHECK ((source_hash ~ '^[a-f0-9]{64}$'::text)),
    CONSTRAINT item_provider_images_width_check CHECK (((width >= 1) AND (width <= 16384)))
);


--
-- Name: item_provider_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_provider_sources (
    item_id text NOT NULL,
    provider text NOT NULL,
    provider_id text NOT NULL,
    source_url text NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    fields jsonb NOT NULL,
    fetched_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT item_provider_sources_fields_check CHECK ((jsonb_typeof(fields) = 'object'::text)),
    CONSTRAINT item_provider_sources_language_check CHECK ((length(language) <= 32)),
    CONSTRAINT item_provider_sources_provider_check CHECK ((provider = ANY (ARRAY['tmdb'::text, 'musicbrainz'::text]))),
    CONSTRAINT item_provider_sources_provider_id_check CHECK (((length(provider_id) >= 1) AND (length(provider_id) <= 256))),
    CONSTRAINT item_provider_sources_source_url_check CHECK ((length(source_url) <= 2048))
);


--
-- Name: item_subtitle_provider_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_subtitle_provider_sources (
    item_id text NOT NULL,
    stream_index integer NOT NULL,
    provider text NOT NULL,
    provider_id text NOT NULL,
    downloaded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT item_subtitle_provider_sources_provider_check CHECK ((provider = 'opensubtitles'::text)),
    CONSTRAINT item_subtitle_provider_sources_provider_id_check CHECK (((length(provider_id) >= 1) AND (length(provider_id) <= 256)))
);


--
-- Name: item_subtitles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_subtitles (
    item_id text NOT NULL,
    root_id text NOT NULL,
    stream_index integer NOT NULL,
    active boolean DEFAULT true NOT NULL,
    relative_path text NOT NULL,
    file_identity text NOT NULL,
    source_hash text NOT NULL,
    file_size bigint NOT NULL,
    modified_at timestamp with time zone NOT NULL,
    change_time_ns bigint NOT NULL,
    codec text NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    is_forced boolean DEFAULT false NOT NULL,
    is_hearing_impaired boolean DEFAULT false NOT NULL,
    mime_type text NOT NULL,
    detached boolean DEFAULT false NOT NULL,
    CONSTRAINT item_subtitles_change_time_ns_check CHECK ((change_time_ns >= 0)),
    CONSTRAINT item_subtitles_check CHECK ((((codec = 'srt'::text) AND (mime_type = 'application/x-subrip'::text)) OR ((codec = 'vtt'::text) AND (mime_type = 'text/vtt'::text)) OR ((codec = ANY (ARRAY['ass'::text, 'ssa'::text])) AND (mime_type = 'text/x-ssa'::text)))),
    CONSTRAINT item_subtitles_codec_check CHECK ((codec = ANY (ARRAY['srt'::text, 'vtt'::text, 'ass'::text, 'ssa'::text]))),
    CONSTRAINT item_subtitles_file_size_check CHECK (((file_size >= 1) AND (file_size <= 8388608))),
    CONSTRAINT item_subtitles_mime_type_check CHECK ((mime_type = ANY (ARRAY['application/x-subrip'::text, 'text/vtt'::text, 'text/x-ssa'::text]))),
    CONSTRAINT item_subtitles_relative_path_check CHECK (((relative_path <> ''::text) AND (relative_path !~~ '/%'::text) AND (POSITION((chr(92)) IN (relative_path)) = 0) AND (relative_path !~ '(^|/)[.][.](/|$)'::text))),
    CONSTRAINT item_subtitles_source_hash_check CHECK ((source_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT item_subtitles_stream_index_check CHECK (((stream_index >= 0) AND (stream_index <= 2147483647)))
);


--
-- Name: item_theme_resources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE item_theme_resources (
    resource_item_id text NOT NULL,
    owner_item_id text NOT NULL,
    kind text NOT NULL,
    active boolean NOT NULL,
    CONSTRAINT item_theme_resources_distinct_owner_check CHECK ((resource_item_id <> owner_item_id)),
    CONSTRAINT item_theme_resources_kind_check CHECK ((kind = ANY (ARRAY['song'::text, 'video'::text])))
);


--
-- Name: libraries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE libraries (
    id text NOT NULL,
    name text NOT NULL,
    collection_type text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_scan_at timestamp with time zone,
    revision bigint DEFAULT 1 NOT NULL,
    options jsonb DEFAULT '{"EnableLocalImages": true, "EnableOnlineImages": false, "EnableLocalMetadata": true, "EnableIntroDetection": false, "EnableEmbeddedArtwork": true, "EnableCreditsDetection": false, "EnablePreviewGeneration": false, "EnableAudioWaveformGeneration": false, "EnableSubtitleTimelineGeneration": false, "EnableBackgroundPreviewGeneration": false}'::jsonb NOT NULL,
    CONSTRAINT libraries_collection_type_check CHECK ((collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'music'::text, 'mixed'::text]))),
    CONSTRAINT libraries_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 128))),
    CONSTRAINT libraries_options_check CHECK (((jsonb_typeof(options) = 'object'::text) AND (options ?& ARRAY['EnableLocalMetadata'::text, 'EnableLocalImages'::text, 'EnableEmbeddedArtwork'::text]) AND (((((((((((options - 'EnableLocalMetadata'::text) - 'EnableLocalImages'::text) - 'EnableEmbeddedArtwork'::text) - 'EnableOnlineImages'::text) - 'EnableIntroDetection'::text) - 'EnablePreviewGeneration'::text) - 'EnableBackgroundPreviewGeneration'::text) - 'EnableAudioWaveformGeneration'::text) - 'EnableCreditsDetection'::text) - 'EnableSubtitleTimelineGeneration'::text) = '{}'::jsonb) AND (jsonb_typeof((options -> 'EnableLocalMetadata'::text)) = 'boolean'::text) AND (jsonb_typeof((options -> 'EnableLocalImages'::text)) = 'boolean'::text) AND (jsonb_typeof((options -> 'EnableEmbeddedArtwork'::text)) = 'boolean'::text) AND ((NOT (options ? 'EnableOnlineImages'::text)) OR (jsonb_typeof((options -> 'EnableOnlineImages'::text)) = 'boolean'::text)) AND (((options -> 'EnableOnlineImages'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))) AND ((NOT (options ? 'EnableIntroDetection'::text)) OR (jsonb_typeof((options -> 'EnableIntroDetection'::text)) = 'boolean'::text)) AND (((options -> 'EnableIntroDetection'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = 'tvshows'::text)) AND ((NOT (options ? 'EnablePreviewGeneration'::text)) OR (jsonb_typeof((options -> 'EnablePreviewGeneration'::text)) = 'boolean'::text)) AND (((options -> 'EnablePreviewGeneration'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))) AND ((NOT (options ? 'EnableBackgroundPreviewGeneration'::text)) OR (jsonb_typeof((options -> 'EnableBackgroundPreviewGeneration'::text)) = 'boolean'::text)) AND (((options -> 'EnableBackgroundPreviewGeneration'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))) AND ((NOT (options ? 'EnableAudioWaveformGeneration'::text)) OR (jsonb_typeof((options -> 'EnableAudioWaveformGeneration'::text)) = 'boolean'::text)) AND (((options -> 'EnableAudioWaveformGeneration'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))) AND ((NOT (options ? 'EnableCreditsDetection'::text)) OR (jsonb_typeof((options -> 'EnableCreditsDetection'::text)) = 'boolean'::text)) AND (((options -> 'EnableCreditsDetection'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))) AND ((NOT (options ? 'EnableSubtitleTimelineGeneration'::text)) OR (jsonb_typeof((options -> 'EnableSubtitleTimelineGeneration'::text)) = 'boolean'::text)) AND (((options -> 'EnableSubtitleTimelineGeneration'::text) IS DISTINCT FROM 'true'::jsonb) OR (collection_type = ANY (ARRAY['movies'::text, 'tvshows'::text, 'mixed'::text]))))),
    CONSTRAINT libraries_revision_check CHECK ((revision > 0))
);


--
-- Name: library_roots; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE library_roots (
    id text NOT NULL,
    library_id text NOT NULL,
    path text NOT NULL,
    allowed_path text NOT NULL,
    relative_path text NOT NULL,
    binding_revision bigint DEFAULT 1 NOT NULL,
    storage_binding jsonb,
    bound_at timestamp with time zone,
    bound_by text,
    CONSTRAINT library_roots_binding_revision_check CHECK ((binding_revision > 0)),
    CONSTRAINT library_roots_storage_binding_check CHECK ((((storage_binding IS NULL) AND (bound_at IS NULL) AND (bound_by IS NULL)) OR ((storage_binding IS NOT NULL) AND (jsonb_typeof(storage_binding) = 'object'::text) AND (octet_length((storage_binding)::text) <= 4194304) AND (bound_at IS NOT NULL) AND isfinite(bound_at) AND (bound_by IS NOT NULL) AND ((octet_length(bound_by) >= 1) AND (octet_length(bound_by) <= 256)) AND ((bound_by COLLATE "C") ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$'::text))))
);


--
-- Name: local_metadata_ingest; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE local_metadata_ingest (
    item_id text NOT NULL,
    scan_job_id text NOT NULL,
    directory_identity text NOT NULL,
    source_key text NOT NULL,
    index_number integer NOT NULL,
    parent_index_number integer NOT NULL,
    parent_number_defined boolean NOT NULL,
    import_nfo boolean NOT NULL,
    import_images boolean NOT NULL,
    enrich_online boolean NOT NULL,
    nfo_attempts integer DEFAULT 0 NOT NULL,
    nfo_retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    images_attempts integer DEFAULT 0 NOT NULL,
    images_retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    CONSTRAINT local_metadata_ingest_check CHECK ((import_nfo OR import_images OR enrich_online)),
    CONSTRAINT local_metadata_ingest_directory_identity_check CHECK (((octet_length(directory_identity) >= 1) AND (octet_length(directory_identity) <= 128))),
    CONSTRAINT local_metadata_ingest_images_attempts_check CHECK ((images_attempts >= 0)),
    CONSTRAINT local_metadata_ingest_index_number_check CHECK ((index_number >= 0)),
    CONSTRAINT local_metadata_ingest_nfo_attempts_check CHECK ((nfo_attempts >= 0)),
    CONSTRAINT local_metadata_ingest_parent_index_number_check CHECK ((parent_index_number >= 0)),
    CONSTRAINT local_metadata_ingest_source_key_check CHECK (((octet_length(source_key) >= 1) AND (octet_length(source_key) <= 32768)))
);


--
-- Name: local_nfo_recovery_sources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE local_nfo_recovery_sources (
    item_id text NOT NULL,
    scan_job_id text NOT NULL,
    source_key text NOT NULL,
    directory_identity text NOT NULL,
    root_identity text NOT NULL,
    relative_path text NOT NULL,
    media_change_ns bigint NOT NULL,
    document bytea NOT NULL,
    document_hash text NOT NULL,
    CONSTRAINT local_nfo_recovery_sources_document_check CHECK (((octet_length(document) >= 1) AND (octet_length(document) <= 2097152))),
    CONSTRAINT local_nfo_recovery_sources_document_hash_check CHECK (((document_hash COLLATE "C") ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT local_nfo_recovery_sources_media_change_ns_check CHECK ((media_change_ns >= 0))
);


--
-- Name: local_nfo_recovery_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE local_nfo_recovery_work (
    item_id text NOT NULL,
    source_key text NOT NULL,
    directory_identity text NOT NULL,
    root_identity text NOT NULL,
    relative_path text NOT NULL,
    media_change_ns bigint NOT NULL,
    version text NOT NULL,
    reason text NOT NULL,
    confirmed_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    attempts smallint DEFAULT 0 NOT NULL,
    retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    CONSTRAINT local_nfo_recovery_work_attempts_check CHECK (((attempts >= 0) AND (attempts <= 3))),
    CONSTRAINT local_nfo_recovery_work_media_change_ns_check CHECK ((media_change_ns >= 0)),
    CONSTRAINT local_nfo_recovery_work_reason_check CHECK ((reason = ANY (ARRAY['empty'::text, 'malformed'::text]))),
    CONSTRAINT local_nfo_recovery_work_state_check CHECK ((((status = ANY (ARRAY['pending'::text, 'verify_outcome'::text])) = (retry_at < 'infinity'::timestamp with time zone)) AND ((status <> 'pending'::text) OR (attempts < 3)) AND ((status <> 'verify_outcome'::text) OR (attempts = 3)))),
    CONSTRAINT local_nfo_recovery_work_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'no_source'::text, 'write_disabled'::text, 'retry_exhausted'::text, 'awaiting_import'::text, 'verify_outcome'::text]))),
    CONSTRAINT local_nfo_recovery_work_version_check CHECK ((octet_length(version) <= 512))
);


--
-- Name: managed_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE managed_settings (
    id smallint NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    server_name text,
    max_bitrate bigint,
    max_width integer,
    max_height integer,
    max_audio_channels integer,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    server_name_mode text DEFAULT 'deployment'::text NOT NULL,
    compatibility_max_width integer DEFAULT 0 NOT NULL,
    management jsonb DEFAULT '{"Tasks": {"MaxConcurrent": 2, "CacheMaxEntries": 10000, "CacheRetentionDays": 30}, "Metadata": {"MetadataCountryCode": "US", "EnableInternetProviders": false, "PreferredMetadataLanguage": "en"}, "Subtitles": {"DownloadLanguages": ["en"], "DownloadMovieSubtitles": true, "DownloadEpisodeSubtitles": true}}'::jsonb NOT NULL,
    runtime_overrides jsonb DEFAULT '{"H264": null, "HEVC": null, "Network": null, "Threads": null, "Hardware": null, "MetadataDir": null, "Transcoding": null, "SubtitleOptions": null, "EnableThrottling": null, "HostStatusEnabled": null, "VulkanToneMapping": null, "CodecProfileLimits": null, "CodecConfigurations": null, "GeneratedHLSWindows": null, "SoftwareToneMapping": null, "TranscodingTempPath": null, "ExtractionThreadCount": null, "EnablePlaybackRemuxing": null, "HostStatusMediaStorage": null, "SoftwareToneMapOptions": null, "EnableAudioPlaybackTranscoding": null, "EnableVideoPlaybackTranscoding": null}'::jsonb NOT NULL,
    sort_remove_words text[] DEFAULT '{}'::text[] NOT NULL,
    CONSTRAINT managed_runtime_overrides_shape CHECK (
        jsonb_typeof(runtime_overrides) = 'object'
        AND runtime_overrides ?& ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing','MetadataDir','HostStatusEnabled','HostStatusMediaStorage']
        AND runtime_overrides - ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing','MetadataDir','HostStatusEnabled','HostStatusMediaStorage']::text[] = '{}'::jsonb
        AND octet_length(runtime_overrides::text) <= 16384
        AND (runtime_overrides->'Network' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'Network') = 'object'
            AND runtime_overrides->'Network' ?& ARRAY['BindHost','HttpPort']
            AND (runtime_overrides->'Network') - ARRAY['BindHost','HttpPort']::text[] = '{}'::jsonb
            AND (runtime_overrides->'Network'->'BindHost' = 'null'::jsonb OR (
                jsonb_typeof(runtime_overrides->'Network'->'BindHost') = 'string'
                AND octet_length(runtime_overrides->'Network'->>'BindHost') <= 45
                AND runtime_overrides->'Network'->>'BindHost' ~ '^[0-9A-Fa-f:.]*$'))
            AND (runtime_overrides->'Network'->'HttpPort' = 'null'::jsonb OR CASE
                WHEN jsonb_typeof(runtime_overrides->'Network'->'HttpPort') = 'number'
                    AND runtime_overrides->'Network'->>'HttpPort' ~ '^[0-9]{1,5}$'
                THEN (runtime_overrides->'Network'->>'HttpPort')::integer BETWEEN 1 AND 65535 ELSE false END)))
        AND (runtime_overrides->'Hardware' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'Hardware') = 'object'
            AND runtime_overrides->'Hardware' ?& ARRAY['Decode','Encode','DeviceID']
            AND (runtime_overrides->'Hardware') - ARRAY['Decode','Encode','DeviceID']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'Hardware'->'Decode') = 'string'
            AND runtime_overrides->'Hardware'->>'Decode' IN ('software','vaapi')
            AND jsonb_typeof(runtime_overrides->'Hardware'->'Encode') = 'string'
            AND runtime_overrides->'Hardware'->>'Encode' IN ('software','vaapi')
            AND jsonb_typeof(runtime_overrides->'Hardware'->'DeviceID') = 'string'
            AND (runtime_overrides->'Hardware'->>'DeviceID' ~ '^[A-Za-z0-9_-]{1,128}$'
                OR (runtime_overrides->'Hardware'->>'DeviceID' = ''
                    AND runtime_overrides->'Hardware'->>'Decode' = 'software'
                    AND runtime_overrides->'Hardware'->>'Encode' = 'software'))))
        AND (runtime_overrides->'Threads' = 'null'::jsonb OR CASE
            WHEN jsonb_typeof(runtime_overrides->'Threads') = 'number' AND runtime_overrides->>'Threads' ~ '^[0-9]{1,2}$'
            THEN (runtime_overrides->>'Threads')::integer BETWEEN 1 AND 64 ELSE false END)
        AND (runtime_overrides->'H264' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'H264') = 'object'
            AND runtime_overrides->'H264' ?& ARRAY['Preset','RateControl','CRF']
            AND (runtime_overrides->'H264') - ARRAY['Preset','RateControl','CRF','ThreadCount','ThreadCountSet','X264Options']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'H264'->'Preset') = 'string'
            AND runtime_overrides->'H264'->>'Preset' IN ('superfast','veryfast','faster','fast','medium','slow','slower','veryslow')
            AND jsonb_typeof(runtime_overrides->'H264'->'RateControl') = 'string'
            AND runtime_overrides->'H264'->>'RateControl' IN ('bitrate','capped_crf')
            AND CASE WHEN jsonb_typeof(runtime_overrides->'H264'->'CRF') = 'number' AND runtime_overrides->'H264'->>'CRF' ~ '^[0-9]{1,2}$'
                THEN (runtime_overrides->'H264'->>'CRF')::integer BETWEEN 1 AND 51 ELSE false END
            AND (NOT (runtime_overrides->'H264' ? 'ThreadCountSet') OR runtime_overrides->'H264'->'ThreadCountSet' = 'true'::jsonb)
            AND (NOT (runtime_overrides->'H264' ? 'ThreadCount') OR (
                COALESCE(runtime_overrides->'H264'->'ThreadCountSet' = 'true'::jsonb, false)
                AND CASE WHEN jsonb_typeof(runtime_overrides->'H264'->'ThreadCount') = 'number' AND runtime_overrides->'H264'->>'ThreadCount' ~ '^[0-9]{1,2}$'
                    THEN (runtime_overrides->'H264'->>'ThreadCount')::integer BETWEEN 0 AND 16 ELSE false END))
            AND (NOT (runtime_overrides->'H264' ? 'X264Options') OR (
                jsonb_typeof(runtime_overrides->'H264'->'X264Options') = 'string'
                AND octet_length(runtime_overrides->'H264'->>'X264Options') <= 512
                AND runtime_overrides->'H264'->>'X264Options' ~ '^[A-Za-z0-9_,.=:-]*$'))))
        AND (runtime_overrides->'HEVC' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'HEVC') = 'object'
            AND runtime_overrides->'HEVC' ?& ARRAY['Preset','RateControl','CRF']
            AND (runtime_overrides->'HEVC') - ARRAY['Preset','RateControl','CRF','ThreadCount','ThreadCountSet','X264Options']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'HEVC'->'Preset') = 'string'
            AND runtime_overrides->'HEVC'->>'Preset' IN ('ultrafast','superfast','veryfast','faster','fast','medium','slow','slower','veryslow','placebo')
            AND jsonb_typeof(runtime_overrides->'HEVC'->'RateControl') = 'string'
            AND runtime_overrides->'HEVC'->>'RateControl' IN ('bitrate','capped_crf')
            AND CASE WHEN jsonb_typeof(runtime_overrides->'HEVC'->'CRF') = 'number' AND runtime_overrides->'HEVC'->>'CRF' ~ '^[0-9]{1,2}$'
                THEN (runtime_overrides->'HEVC'->>'CRF')::integer BETWEEN 1 AND 51 ELSE false END
            AND (NOT (runtime_overrides->'HEVC' ? 'ThreadCountSet') OR runtime_overrides->'HEVC'->'ThreadCountSet' = 'true'::jsonb)
            AND (NOT (runtime_overrides->'HEVC' ? 'ThreadCount') OR (
                COALESCE(runtime_overrides->'HEVC'->'ThreadCountSet' = 'true'::jsonb, false)
                AND CASE WHEN jsonb_typeof(runtime_overrides->'HEVC'->'ThreadCount') = 'number' AND runtime_overrides->'HEVC'->>'ThreadCount' ~ '^[0-9]{1,2}$'
                    THEN (runtime_overrides->'HEVC'->>'ThreadCount')::integer BETWEEN 0 AND 16 ELSE false END))
            AND (NOT (runtime_overrides->'HEVC' ? 'X264Options') OR (
                jsonb_typeof(runtime_overrides->'HEVC'->'X264Options') = 'string'
                AND octet_length(runtime_overrides->'HEVC'->>'X264Options') <= 512
                AND runtime_overrides->'HEVC'->>'X264Options' = ''))))
        AND jsonb_typeof(runtime_overrides->'SoftwareToneMapping') IN ('boolean','null')
        AND jsonb_typeof(runtime_overrides->'VulkanToneMapping') IN ('boolean','null')
        AND (runtime_overrides->'Transcoding' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'Transcoding') = 'object'
            AND runtime_overrides->'Transcoding' ?& ARRAY['EnableHevcEncoding','EnableHardwareEncoding','DownMixAudioBoost','EnableSubtitleExtraction','EnableOnTheFlyAttachmentExtraction']
            AND (runtime_overrides->'Transcoding') - ARRAY['EnableHevcEncoding','EnableHardwareEncoding','DownMixAudioBoost','EnableSubtitleExtraction','EnableOnTheFlyAttachmentExtraction']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'Transcoding'->'EnableHevcEncoding') = 'boolean'
            AND jsonb_typeof(runtime_overrides->'Transcoding'->'EnableHardwareEncoding') = 'boolean'
            AND jsonb_typeof(runtime_overrides->'Transcoding'->'EnableSubtitleExtraction') = 'boolean'
            AND jsonb_typeof(runtime_overrides->'Transcoding'->'EnableOnTheFlyAttachmentExtraction') = 'boolean'
            AND CASE WHEN jsonb_typeof(runtime_overrides->'Transcoding'->'DownMixAudioBoost') = 'number'
                THEN (runtime_overrides->'Transcoding'->>'DownMixAudioBoost')::numeric BETWEEN 0.1 AND 10 ELSE false END))
        AND (runtime_overrides->'TranscodingTempPath' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'TranscodingTempPath') = 'string'
            AND octet_length(runtime_overrides->>'TranscodingTempPath') <= 4096
            AND (runtime_overrides->>'TranscodingTempPath' = '' OR (
                runtime_overrides->>'TranscodingTempPath' LIKE '/%'
                AND runtime_overrides->>'TranscodingTempPath' <> '/'
                AND runtime_overrides->>'TranscodingTempPath' = btrim(runtime_overrides->>'TranscodingTempPath')
                AND position(chr(92) in runtime_overrides->>'TranscodingTempPath') = 0
                AND runtime_overrides->>'TranscodingTempPath' !~ '[[:cntrl:]]|//|/[.](/|$)|/[.][.](/|$)|/$'))))
        AND (runtime_overrides->'SoftwareToneMapOptions' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'SoftwareToneMapOptions') = 'object'
            AND runtime_overrides->'SoftwareToneMapOptions' ?& ARRAY['ToneMapSizeLimit','SoftwareToneMapAlgorithm']
            AND (runtime_overrides->'SoftwareToneMapOptions') - ARRAY['ToneMapSizeLimit','SoftwareToneMapAlgorithm']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'SoftwareToneMapOptions'->'ToneMapSizeLimit') = 'string'
            AND runtime_overrides->'SoftwareToneMapOptions'->>'ToneMapSizeLimit' IN ('None','Limit420','Limit720','Limit1080')
            AND jsonb_typeof(runtime_overrides->'SoftwareToneMapOptions'->'SoftwareToneMapAlgorithm') = 'string'
            AND runtime_overrides->'SoftwareToneMapOptions'->>'SoftwareToneMapAlgorithm' IN ('Hable','Reinhard','Mobius')))
        AND (runtime_overrides->'CodecConfigurations' = 'null'::jsonb OR (
            CASE WHEN jsonb_typeof(runtime_overrides->'CodecConfigurations') = 'array'
                THEN jsonb_array_length(runtime_overrides->'CodecConfigurations') = 2 ELSE false END
            AND (jsonb_typeof(runtime_overrides->'CodecConfigurations'->0) = 'object'
            AND runtime_overrides->'CodecConfigurations'->0 ?& ARRAY['CodecId','IsEnabled','Priority']
            AND (runtime_overrides->'CodecConfigurations'->0) - ARRAY['CodecId','IsEnabled','Priority']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'CodecConfigurations'->0->'CodecId') = 'string'
            AND runtime_overrides->'CodecConfigurations'->0->>'CodecId' = 'V-E-libx264'
            AND jsonb_typeof(runtime_overrides->'CodecConfigurations'->0->'IsEnabled') = 'boolean'
            AND CASE WHEN jsonb_typeof(runtime_overrides->'CodecConfigurations'->0->'Priority') = 'number'
                AND runtime_overrides->'CodecConfigurations'->0->>'Priority' ~ '^-?[0-9]{1,4}$'
                THEN (runtime_overrides->'CodecConfigurations'->0->>'Priority')::integer BETWEEN -1000 AND 1000 ELSE false END)
            AND (jsonb_typeof(runtime_overrides->'CodecConfigurations'->1) = 'object'
            AND runtime_overrides->'CodecConfigurations'->1 ?& ARRAY['CodecId','IsEnabled','Priority']
            AND (runtime_overrides->'CodecConfigurations'->1) - ARRAY['CodecId','IsEnabled','Priority']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'CodecConfigurations'->1->'CodecId') = 'string'
            AND runtime_overrides->'CodecConfigurations'->1->>'CodecId' = 'V-E-libx265'
            AND jsonb_typeof(runtime_overrides->'CodecConfigurations'->1->'IsEnabled') = 'boolean'
            AND CASE WHEN jsonb_typeof(runtime_overrides->'CodecConfigurations'->1->'Priority') = 'number'
                AND runtime_overrides->'CodecConfigurations'->1->>'Priority' ~ '^-?[0-9]{1,4}$'
                THEN (runtime_overrides->'CodecConfigurations'->1->>'Priority')::integer BETWEEN -1000 AND 1000 ELSE false END)))
        AND jsonb_typeof(runtime_overrides->'EnableThrottling') IN ('boolean','null')
        AND (runtime_overrides->'ExtractionThreadCount' = 'null'::jsonb OR CASE
            WHEN jsonb_typeof(runtime_overrides->'ExtractionThreadCount') = 'number'
                AND runtime_overrides->>'ExtractionThreadCount' ~ '^[0-9]{1,2}$'
            THEN (runtime_overrides->>'ExtractionThreadCount')::integer BETWEEN 0 AND 16 ELSE false END)
        AND (runtime_overrides->'CodecProfileLimits' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'CodecProfileLimits') = 'object'
            AND runtime_overrides->'CodecProfileLimits' ?& ARRAY['H264','HEVC']
            AND (runtime_overrides->'CodecProfileLimits') - ARRAY['H264','HEVC']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'CodecProfileLimits'->'H264') = 'string'
            AND runtime_overrides->'CodecProfileLimits'->>'H264' IN ('baseline','main','high')
            AND jsonb_typeof(runtime_overrides->'CodecProfileLimits'->'HEVC') = 'string'
            AND runtime_overrides->'CodecProfileLimits'->>'HEVC' IN ('main','main10')))
        AND (runtime_overrides->'SubtitleOptions' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'SubtitleOptions') = 'object'
            AND runtime_overrides->'SubtitleOptions' ?& ARRAY['AllowAssToText']
            AND (runtime_overrides->'SubtitleOptions') - ARRAY['AllowAssToText']::text[] = '{}'::jsonb
            AND jsonb_typeof(runtime_overrides->'SubtitleOptions'->'AllowAssToText') = 'boolean'))
        AND jsonb_typeof(runtime_overrides->'GeneratedHLSWindows') IN ('boolean','null')
        AND jsonb_typeof(runtime_overrides->'EnableVideoPlaybackTranscoding') IN ('boolean','null')
        AND jsonb_typeof(runtime_overrides->'EnableAudioPlaybackTranscoding') IN ('boolean','null')
        AND jsonb_typeof(runtime_overrides->'EnablePlaybackRemuxing') IN ('boolean','null')
        AND (runtime_overrides->'MetadataDir' = 'null'::jsonb OR (
            jsonb_typeof(runtime_overrides->'MetadataDir') = 'string'
            AND octet_length(runtime_overrides->>'MetadataDir') <= 4096
            AND (runtime_overrides->>'MetadataDir' = '' OR (
                runtime_overrides->>'MetadataDir' LIKE '/%'
                AND runtime_overrides->>'MetadataDir' <> '/'
                AND runtime_overrides->>'MetadataDir' = btrim(runtime_overrides->>'MetadataDir')
                AND position(chr(92) in runtime_overrides->>'MetadataDir') = 0
                AND runtime_overrides->>'MetadataDir' !~ '[[:cntrl:]]|//|/[.](/|$)|/[.][.](/|$)|/$'))))
        AND jsonb_typeof(runtime_overrides->'HostStatusEnabled') IN ('boolean','null')
        AND jsonb_typeof(runtime_overrides->'HostStatusMediaStorage') IN ('boolean','null')
    ),
    CONSTRAINT managed_settings_compatibility_max_width_check CHECK (((compatibility_max_width >= 0) AND (compatibility_max_width <= 8192))),
    CONSTRAINT managed_settings_id_check CHECK ((id = 1)),
    CONSTRAINT managed_settings_management_check CHECK ((jsonb_typeof(management) = 'object'::text)),
    CONSTRAINT managed_settings_max_audio_channels_check CHECK (((max_audio_channels >= 1) AND (max_audio_channels <= 8))),
    CONSTRAINT managed_settings_max_bitrate_check CHECK (((max_bitrate >= 1) AND (max_bitrate <= 1000000000))),
    CONSTRAINT managed_settings_max_height_check CHECK (((max_height >= 1) AND (max_height <= 8192))),
    CONSTRAINT managed_settings_max_width_check CHECK (((max_width >= 1) AND (max_width <= 8192))),
    CONSTRAINT managed_settings_revision_check CHECK ((revision > 0)),
    CONSTRAINT managed_settings_server_name_mode_check CHECK ((server_name_mode = ANY (ARRAY['deployment'::text, 'custom'::text, 'empty'::text, 'unset'::text]))),
    CONSTRAINT managed_settings_server_name_state_check CHECK ((((server_name_mode = ANY (ARRAY['deployment'::text, 'unset'::text])) AND (server_name IS NULL)) OR ((server_name_mode = 'empty'::text) AND (server_name IS NOT NULL) AND (server_name = ''::text)) OR ((server_name_mode = 'custom'::text) AND (server_name IS NOT NULL) AND ((octet_length(server_name) >= 1) AND (octet_length(server_name) <= 128))))),
    CONSTRAINT managed_settings_sort_remove_words_check CHECK (goby_valid_sort_remove_words(sort_remove_words))
);


--
-- Name: media_collection_entries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_collection_entries (
    id bigint NOT NULL,
    collection_id text NOT NULL,
    item_id text NOT NULL,
    "position" integer NOT NULL,
    CONSTRAINT media_collection_entries_check CHECK ((collection_id <> item_id)),
    CONSTRAINT media_collection_entries_position_check CHECK (("position" >= 0))
);


--
-- Name: media_collection_entries_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE media_collection_entries ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME media_collection_entries_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: media_collection_shares; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_collection_shares (
    collection_id text NOT NULL,
    user_id text NOT NULL,
    can_edit boolean DEFAULT false NOT NULL
);


--
-- Name: media_collections; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_collections (
    item_id text NOT NULL,
    owner_id text NOT NULL,
    kind text NOT NULL,
    media_type text DEFAULT ''::text NOT NULL,
    is_public boolean DEFAULT false NOT NULL,
    is_locked boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT media_collections_kind_check CHECK ((kind = ANY (ARRAY['Playlist'::text, 'BoxSet'::text]))),
    CONSTRAINT media_collections_media_type_check CHECK ((media_type = ANY (ARRAY[''::text, 'Audio'::text, 'Video'::text])))
);


--
-- Name: media_deletion_operations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_deletion_operations (
    id text NOT NULL,
    item_id text NOT NULL,
    library_id text NOT NULL,
    root_id text NOT NULL,
    actor_id text NOT NULL,
    credential_id text NOT NULL,
    origin_host text NOT NULL,
    kind text NOT NULL,
    subtitle_index integer DEFAULT '-1'::integer NOT NULL,
    state text NOT NULL,
    source_snapshot jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT media_deletion_operations_check CHECK ((((kind = 'media'::text) AND (subtitle_index = '-1'::integer)) OR ((kind = 'subtitle'::text) AND (subtitle_index >= 0)))),
    CONSTRAINT media_deletion_operations_kind_check CHECK ((kind = ANY (ARRAY['media'::text, 'subtitle'::text]))),
    CONSTRAINT media_deletion_operations_origin_host_check CHECK ((origin_host ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT media_deletion_operations_source_snapshot_check CHECK ((jsonb_typeof(source_snapshot) = 'object'::text)),
    CONSTRAINT media_deletion_operations_state_check CHECK ((state = ANY (ARRAY['prepared'::text, 'catalog_removed'::text])))
);


--
-- Name: media_operation_cues; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_operation_cues (
    operation_id text NOT NULL,
    ordinal integer NOT NULL,
    original_start_ticks bigint NOT NULL,
    original_end_ticks bigint NOT NULL,
    original_text text NOT NULL,
    start_ticks bigint NOT NULL,
    end_ticks bigint NOT NULL,
    text text NOT NULL,
    included boolean DEFAULT true NOT NULL,
    confidence double precision,
    warnings jsonb DEFAULT '[]'::jsonb NOT NULL,
    image_sha256 text DEFAULT ''::text NOT NULL,
    image_png bytea DEFAULT '\x'::bytea NOT NULL,
    is_forced boolean DEFAULT false NOT NULL,
    is_hearing_impaired boolean DEFAULT false NOT NULL,
    CONSTRAINT media_operation_cues_check CHECK ((original_end_ticks > original_start_ticks)),
    CONSTRAINT media_operation_cues_check1 CHECK ((end_ticks > start_ticks)),
    CONSTRAINT media_operation_cues_confidence_check CHECK ((((confidence >= (0)::double precision) AND (confidence <= (100)::double precision)) AND (confidence <> 'NaN'::double precision))),
    CONSTRAINT media_operation_cues_image_png_check CHECK ((octet_length(image_png) <= 1048576)),
    CONSTRAINT media_operation_cues_image_sha256_check CHECK (((image_sha256 = ''::text) OR (image_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT media_operation_cues_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 49999))),
    CONSTRAINT media_operation_cues_original_start_ticks_check CHECK ((original_start_ticks >= 0)),
    CONSTRAINT media_operation_cues_original_text_check CHECK ((octet_length(original_text) <= 262144)),
    CONSTRAINT media_operation_cues_start_ticks_check CHECK ((start_ticks >= 0)),
    CONSTRAINT media_operation_cues_text_check CHECK ((octet_length(text) <= 262144)),
    CONSTRAINT media_operation_cues_warnings_check CHECK (((jsonb_typeof(warnings) = 'array'::text) AND (octet_length((warnings)::text) <= 16384)))
);


--
-- Name: media_operations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE media_operations (
    id text NOT NULL,
    kind text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    item_id text,
    library_id text,
    root_id text,
    source_item_id text NOT NULL,
    source_library_id text NOT NULL,
    source_root_id text NOT NULL,
    request_actor_id text NOT NULL,
    request_credential_id text NOT NULL,
    request_id text NOT NULL,
    request_fingerprint bytea NOT NULL,
    media_source_id text NOT NULL,
    source_revision text NOT NULL,
    stream_index integer NOT NULL,
    parameters jsonb NOT NULL,
    source_snapshot jsonb NOT NULL,
    execution_snapshot jsonb NOT NULL,
    state text NOT NULL,
    worker_token text DEFAULT ''::text NOT NULL,
    progress_stage text DEFAULT ''::text NOT NULL,
    processed bigint DEFAULT 0 NOT NULL,
    total bigint DEFAULT 0 NOT NULL,
    cancel_requested_at timestamp with time zone,
    result_summary jsonb DEFAULT '{}'::jsonb NOT NULL,
    result_hash text DEFAULT ''::text NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    error_message text DEFAULT ''::text NOT NULL,
    publication_phase text DEFAULT 'none'::text NOT NULL,
    journal jsonb DEFAULT '{}'::jsonb NOT NULL,
    apply_actor_id text DEFAULT ''::text NOT NULL,
    apply_credential_id text DEFAULT ''::text NOT NULL,
    apply_request_id text DEFAULT ''::text NOT NULL,
    apply_fingerprint bytea,
    apply_revision bigint,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT media_operations_apply_actor_id_check CHECK ((octet_length(apply_actor_id) <= 128)),
    CONSTRAINT media_operations_apply_credential_id_check CHECK ((octet_length(apply_credential_id) <= 128)),
    CONSTRAINT media_operations_apply_fingerprint_check CHECK ((octet_length(apply_fingerprint) = 32)),
    CONSTRAINT media_operations_apply_request_id_check CHECK ((octet_length(apply_request_id) <= 128)),
    CONSTRAINT media_operations_apply_revision_check CHECK ((apply_revision > 0)),
    CONSTRAINT media_operations_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT media_operations_error_message_check CHECK ((octet_length(error_message) <= 2048)),
    CONSTRAINT media_operations_execution_snapshot_check CHECK (((jsonb_typeof(execution_snapshot) = 'object'::text) AND (octet_length((execution_snapshot)::text) <= 262144))),
    CONSTRAINT media_operations_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT media_operations_journal_check CHECK (((jsonb_typeof(journal) = 'object'::text) AND (octet_length((journal)::text) <= 262144))),
    CONSTRAINT media_operations_kind_check CHECK ((kind = ANY (ARRAY['remove_embedded_subtitle'::text, 'subtitle_ocr'::text]))),
    CONSTRAINT media_operations_media_source_id_check CHECK (((octet_length(media_source_id) >= 1) AND (octet_length(media_source_id) <= 256))),
    CONSTRAINT media_operations_parameters_check CHECK (((jsonb_typeof(parameters) = 'object'::text) AND (octet_length((parameters)::text) <= 16384))),
    CONSTRAINT media_operations_processed_check CHECK ((processed >= 0)),
    CONSTRAINT media_operations_progress_stage_check CHECK ((octet_length(progress_stage) <= 64)),
    CONSTRAINT media_operations_publication_phase_check CHECK ((publication_phase = ANY (ARRAY['none'::text, 'prepared'::text, 'catalog_committed'::text, 'done'::text]))),
    CONSTRAINT media_operations_request_actor_id_check CHECK (((octet_length(request_actor_id) >= 1) AND (octet_length(request_actor_id) <= 128))),
    CONSTRAINT media_operations_request_credential_id_check CHECK (((octet_length(request_credential_id) >= 1) AND (octet_length(request_credential_id) <= 128))),
    CONSTRAINT media_operations_request_fingerprint_check CHECK ((octet_length(request_fingerprint) = 32)),
    CONSTRAINT media_operations_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128))),
    CONSTRAINT media_operations_result_hash_check CHECK (((result_hash = ''::text) OR (result_hash ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT media_operations_result_summary_check CHECK (((jsonb_typeof(result_summary) = 'object'::text) AND (octet_length((result_summary)::text) <= 262144))),
    CONSTRAINT media_operations_revision_check CHECK ((revision > 0)),
    CONSTRAINT media_operations_source_item_id_check CHECK (((octet_length(source_item_id) >= 1) AND (octet_length(source_item_id) <= 128))),
    CONSTRAINT media_operations_source_library_id_check CHECK (((octet_length(source_library_id) >= 1) AND (octet_length(source_library_id) <= 128))),
    CONSTRAINT media_operations_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 256))),
    CONSTRAINT media_operations_source_root_id_check CHECK (((octet_length(source_root_id) >= 1) AND (octet_length(source_root_id) <= 128))),
    CONSTRAINT media_operations_source_snapshot_check CHECK (((jsonb_typeof(source_snapshot) = 'object'::text) AND (octet_length((source_snapshot)::text) <= 262144))),
    CONSTRAINT media_operations_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'ready'::text, 'applying'::text, 'completed'::text, 'failed'::text, 'cancelled'::text, 'interrupted'::text, 'stale'::text, 'recovery_required'::text]))),
    CONSTRAINT media_operations_stream_index_check CHECK (((stream_index >= 0) AND (stream_index <= 4095))),
    CONSTRAINT media_operations_total_check CHECK ((total >= 0)),
    CONSTRAINT media_operations_worker_token_check CHECK (((worker_token = ''::text) OR (worker_token ~ '^[0-9a-f]{32}$'::text)))
);


--
-- Name: notification_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE notification_deliveries (
    id text NOT NULL,
    registration_id text NOT NULL,
    registration_revision bigint NOT NULL,
    transport_revision bigint NOT NULL,
    source_sequence bigint NOT NULL,
    kind text NOT NULL,
    refs jsonb NOT NULL,
    recursive boolean DEFAULT false NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    due_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    lease_id text DEFAULT ''::text NOT NULL,
    lease_until timestamp with time zone,
    outcome text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT notification_deliveries_attempts_check CHECK (((attempts >= 0) AND (attempts <= 5))),
    CONSTRAINT notification_deliveries_check CHECK ((((state = 'sending'::text) AND (lease_id <> ''::text) AND (lease_until IS NOT NULL)) OR ((state <> 'sending'::text) AND (lease_id = ''::text) AND (lease_until IS NULL)))),
    CONSTRAINT notification_deliveries_id_check CHECK ((octet_length(id) = 32)),
    CONSTRAINT notification_deliveries_kind_check CHECK ((kind = ANY (ARRAY['CatalogInvalidated'::text, 'UserDataInvalidated'::text, 'ResyncRequired'::text, 'Test'::text]))),
    CONSTRAINT notification_deliveries_lease_id_check CHECK ((octet_length(lease_id) = ANY (ARRAY[0, 32]))),
    CONSTRAINT notification_deliveries_outcome_check CHECK ((octet_length(outcome) <= 64)),
    CONSTRAINT notification_deliveries_refs_check CHECK (((jsonb_typeof(refs) = 'array'::text) AND (jsonb_array_length(refs) <= 4096) AND (octet_length((refs)::text) <= 524288))),
    CONSTRAINT notification_deliveries_registration_revision_check CHECK ((registration_revision > 0)),
    CONSTRAINT notification_deliveries_source_sequence_check CHECK ((source_sequence >= 0)),
    CONSTRAINT notification_deliveries_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'sending'::text, 'delivered'::text, 'failed'::text, 'cancelled'::text, 'suppressed'::text]))),
    CONSTRAINT notification_deliveries_transport_revision_check CHECK ((transport_revision > 0))
);


--
-- Name: notification_journal_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE notification_journal_state (
    id integer NOT NULL,
    sequence bigint DEFAULT 0 NOT NULL,
    CONSTRAINT notification_journal_state_id_check CHECK ((id = 1)),
    CONSTRAINT notification_journal_state_sequence_check CHECK ((sequence >= 0))
);


--
-- Name: notification_registrations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE notification_registrations (
    id text NOT NULL,
    session_id text NOT NULL,
    user_id text NOT NULL,
    device_id text NOT NULL,
    peer_ip text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    event_ids text[] NOT NULL,
    token_ciphertext bytea NOT NULL,
    token_generation bigint DEFAULT 1 NOT NULL,
    source_cursor bigint DEFAULT 0 NOT NULL,
    last_outcome text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT notification_registrations_device_id_check CHECK ((octet_length(device_id) <= 256)),
    CONSTRAINT notification_registrations_event_ids_check CHECK ((((cardinality(event_ids) >= 1) AND (cardinality(event_ids) <= 2)) AND (array_position(event_ids, NULL::text) IS NULL) AND (event_ids <@ ARRAY['CatalogInvalidated'::text, 'UserDataInvalidated'::text]))),
    CONSTRAINT notification_registrations_id_check CHECK ((octet_length(id) = 32)),
    CONSTRAINT notification_registrations_last_outcome_check CHECK ((octet_length(last_outcome) <= 64)),
    CONSTRAINT notification_registrations_peer_ip_check CHECK ((octet_length(peer_ip) <= 64)),
    CONSTRAINT notification_registrations_revision_check CHECK ((revision > 0)),
    CONSTRAINT notification_registrations_source_cursor_check CHECK ((source_cursor >= 0)),
    CONSTRAINT notification_registrations_token_ciphertext_check CHECK (((octet_length(token_ciphertext) >= 48) AND (octet_length(token_ciphertext) <= 2080))),
    CONSTRAINT notification_registrations_token_generation_check CHECK ((token_generation > 0))
);


--
-- Name: notification_source_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE notification_source_events (
    id text NOT NULL,
    sequence bigint NOT NULL,
    kind text NOT NULL,
    user_id text,
    refs jsonb NOT NULL,
    recursive boolean DEFAULT false NOT NULL,
    resync boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT notification_source_events_check CHECK ((((kind = 'CatalogInvalidated'::text) AND (user_id IS NULL)) OR ((kind = 'UserDataInvalidated'::text) AND (user_id IS NOT NULL)))),
    CONSTRAINT notification_source_events_id_check CHECK ((octet_length(id) = 32)),
    CONSTRAINT notification_source_events_kind_check CHECK ((kind = ANY (ARRAY['CatalogInvalidated'::text, 'UserDataInvalidated'::text]))),
    CONSTRAINT notification_source_events_refs_check CHECK (((jsonb_typeof(refs) = 'array'::text) AND (jsonb_array_length(refs) <= 4096) AND (octet_length((refs)::text) <= 524288))),
    CONSTRAINT notification_source_events_sequence_check CHECK ((sequence > 0))
);


--
-- Name: notification_transport; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE notification_transport (
    id integer NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    endpoint text DEFAULT ''::text NOT NULL,
    allowed_networks text[] DEFAULT '{}'::text[] NOT NULL,
    credential_ciphertext bytea,
    credential_generation bigint DEFAULT 1 NOT NULL,
    CONSTRAINT notification_transport_allowed_networks_check CHECK (((cardinality(allowed_networks) <= 32) AND (array_position(allowed_networks, NULL::text) IS NULL))),
    CONSTRAINT notification_transport_check CHECK (((NOT enabled) OR ((endpoint <> ''::text) AND (credential_ciphertext IS NOT NULL)))),
    CONSTRAINT notification_transport_credential_ciphertext_check CHECK (((octet_length(credential_ciphertext) >= 48) AND (octet_length(credential_ciphertext) <= 2080))),
    CONSTRAINT notification_transport_credential_generation_check CHECK ((credential_generation > 0)),
    CONSTRAINT notification_transport_endpoint_check CHECK ((octet_length(endpoint) <= 2048)),
    CONSTRAINT notification_transport_id_check CHECK ((id = 1)),
    CONSTRAINT notification_transport_revision_check CHECK ((revision > 0))
);


--
-- Name: play_sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE play_sessions (
    id text NOT NULL,
    user_id text,
    auth_session_id text NOT NULL,
    device_id text NOT NULL,
    item_id text NOT NULL,
    media_source_id text NOT NULL,
    state text NOT NULL,
    position_ticks bigint DEFAULT 0 NOT NULL,
    duration_ticks bigint NOT NULL,
    counted boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    started_at timestamp with time zone,
    stopped_at timestamp with time zone,
    player_state jsonb DEFAULT '{}'::jsonb NOT NULL,
    client_correlated boolean DEFAULT false NOT NULL,
    application_client_id text,
    is_dynamic boolean DEFAULT false NOT NULL,
    playback_revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT play_sessions_check1 CHECK ((id <> auth_session_id)),
    CONSTRAINT play_sessions_duration_ticks_check CHECK ((duration_ticks >= 0)),
    CONSTRAINT play_sessions_playback_revision_nonnegative CHECK ((playback_revision >= 0)),
    CONSTRAINT play_sessions_player_state_booleans CHECK ((((NOT (player_state ? 'CanSeek'::text)) OR (jsonb_typeof((player_state -> 'CanSeek'::text)) = 'boolean'::text)) AND ((NOT (player_state ? 'IsMuted'::text)) OR (jsonb_typeof((player_state -> 'IsMuted'::text)) = 'boolean'::text)) AND ((NOT (player_state ? 'Shuffle'::text)) OR (jsonb_typeof((player_state -> 'Shuffle'::text)) = 'boolean'::text)))),
    CONSTRAINT play_sessions_player_state_enums CHECK ((((NOT (player_state ? 'PlayMethod'::text)) OR ((jsonb_typeof((player_state -> 'PlayMethod'::text)) = 'string'::text) AND ((player_state ->> 'PlayMethod'::text) = ANY (ARRAY['DirectPlay'::text, 'DirectStream'::text, 'Transcode'::text])))) AND ((NOT (player_state ? 'RepeatMode'::text)) OR ((jsonb_typeof((player_state -> 'RepeatMode'::text)) = 'string'::text) AND ((player_state ->> 'RepeatMode'::text) = ANY (ARRAY['RepeatNone'::text, 'RepeatAll'::text, 'RepeatOne'::text])))))),
    CONSTRAINT play_sessions_player_state_integers CHECK ((((NOT (player_state ? 'VolumeLevel'::text)) OR
CASE
    WHEN ((jsonb_typeof((player_state -> 'VolumeLevel'::text)) = 'number'::text) AND ((player_state ->> 'VolumeLevel'::text) ~ '^-?[0-9]+$'::text)) THEN ((((player_state ->> 'VolumeLevel'::text))::numeric >= (0)::numeric) AND (((player_state ->> 'VolumeLevel'::text))::numeric <= (100)::numeric))
    ELSE false
END) AND ((NOT (player_state ? 'AudioStreamIndex'::text)) OR
CASE
    WHEN ((jsonb_typeof((player_state -> 'AudioStreamIndex'::text)) = 'number'::text) AND ((player_state ->> 'AudioStreamIndex'::text) ~ '^-?[0-9]+$'::text)) THEN ((((player_state ->> 'AudioStreamIndex'::text))::numeric >= ('-1'::integer)::numeric) AND (((player_state ->> 'AudioStreamIndex'::text))::numeric <= (2147483647)::numeric))
    ELSE false
END) AND ((NOT (player_state ? 'SubtitleStreamIndex'::text)) OR
CASE
    WHEN ((jsonb_typeof((player_state -> 'SubtitleStreamIndex'::text)) = 'number'::text) AND ((player_state ->> 'SubtitleStreamIndex'::text) ~ '^-?[0-9]+$'::text)) THEN ((((player_state ->> 'SubtitleStreamIndex'::text))::numeric >= ('-1'::integer)::numeric) AND (((player_state ->> 'SubtitleStreamIndex'::text))::numeric <= (2147483647)::numeric))
    ELSE false
END) AND ((NOT (player_state ? 'SubtitleOffset'::text)) OR
CASE
    WHEN ((jsonb_typeof((player_state -> 'SubtitleOffset'::text)) = 'number'::text) AND ((player_state ->> 'SubtitleOffset'::text) ~ '^-?[0-9]+$'::text)) THEN ((((player_state ->> 'SubtitleOffset'::text))::numeric >= ('-2147483648'::integer)::numeric) AND (((player_state ->> 'SubtitleOffset'::text))::numeric <= (2147483647)::numeric))
    ELSE false
END))),
    CONSTRAINT play_sessions_player_state_rate CHECK (((NOT (player_state ? 'PlaybackRate'::text)) OR
CASE
    WHEN (jsonb_typeof((player_state -> 'PlaybackRate'::text)) = 'number'::text) THEN ((((player_state ->> 'PlaybackRate'::text))::numeric > (0)::numeric) AND (((player_state ->> 'PlaybackRate'::text))::numeric <= (10)::numeric))
    ELSE false
END)),
    CONSTRAINT play_sessions_player_state_shape CHECK (((jsonb_typeof(player_state) = 'object'::text) AND (octet_length((player_state)::text) <= 2048) AND ((player_state - ARRAY['CanSeek'::text, 'IsMuted'::text, 'VolumeLevel'::text, 'AudioStreamIndex'::text, 'SubtitleStreamIndex'::text, 'PlayMethod'::text, 'RepeatMode'::text, 'PlaybackRate'::text, 'Shuffle'::text, 'SubtitleOffset'::text]) = '{}'::jsonb))),
    CONSTRAINT play_sessions_position_range CHECK ((is_dynamic OR (position_ticks <= duration_ticks))),
    CONSTRAINT play_sessions_position_ticks_check CHECK ((position_ticks >= 0)),
    CONSTRAINT play_sessions_state_check CHECK ((state = ANY (ARRAY['Prepared'::text, 'Playing'::text, 'Paused'::text, 'Stopped'::text, 'Expired'::text])))
);


--
-- Name: provider_configuration; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE provider_configuration (
    id integer NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    configuration_ciphertext bytea,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT provider_configuration_configuration_ciphertext_check CHECK (((octet_length(configuration_ciphertext) >= 34) AND (octet_length(configuration_ciphertext) <= 131104))),
    CONSTRAINT provider_configuration_id_check CHECK ((id = 1)),
    CONSTRAINT provider_configuration_revision_check CHECK ((revision > 0))
);


--
-- Name: runtime_invalidation_epochs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE runtime_invalidation_epochs (
    id smallint NOT NULL,
    auth_epoch bigint NOT NULL,
    catalog_epoch bigint NOT NULL,
    CONSTRAINT runtime_invalidation_epochs_id_check CHECK ((id = 1))
);


--
-- Name: runtime_invalidation_epochs_auth_epoch_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE runtime_invalidation_epochs_auth_epoch_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: runtime_invalidation_epochs_auth_epoch_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE runtime_invalidation_epochs_auth_epoch_seq OWNED BY runtime_invalidation_epochs.auth_epoch;


--
-- Name: runtime_invalidation_epochs_catalog_epoch_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE runtime_invalidation_epochs_catalog_epoch_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: runtime_invalidation_epochs_catalog_epoch_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE runtime_invalidation_epochs_catalog_epoch_seq OWNED BY runtime_invalidation_epochs.catalog_epoch;


--
-- Name: scan_jobs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE scan_jobs (
    id text NOT NULL,
    library_id text NOT NULL,
    status text NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    scanned integer DEFAULT 0 NOT NULL,
    added integer DEFAULT 0 NOT NULL,
    updated integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    cancel_requested boolean DEFAULT false NOT NULL,
    force_probe boolean DEFAULT false NOT NULL,
    task_child_id text,
    target_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    CONSTRAINT scan_jobs_status_check CHECK ((status = ANY (ARRAY['Queued'::text, 'Running'::text, 'Completed'::text, 'Failed'::text, 'Cancelled'::text, 'Interrupted'::text]))),
    CONSTRAINT scan_jobs_target_paths_check CHECK (((jsonb_typeof(target_paths) = 'array'::text) AND (jsonb_array_length(target_paths) <= 32)))
);


--
-- Name: scan_pending_targets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE scan_pending_targets (
    library_id text NOT NULL,
    target_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    force_probe boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT scan_pending_targets_target_paths_check CHECK (((jsonb_typeof(target_paths) = 'array'::text) AND (jsonb_array_length(target_paths) <= 32)))
);


--
-- Name: series_display_order_entries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE series_display_order_entries (
    series_id text NOT NULL,
    season_number integer NOT NULL,
    episode_number integer NOT NULL,
    group_order integer NOT NULL,
    episode_order integer NOT NULL,
    ordinal integer NOT NULL,
    group_name text NOT NULL,
    provider_episode_id text NOT NULL,
    CONSTRAINT series_display_order_entries_episode_number_check CHECK (((episode_number >= 0) AND (episode_number <= 9999))),
    CONSTRAINT series_display_order_entries_episode_order_check CHECK (((episode_order >= 0) AND (episode_order <= 2000))),
    CONSTRAINT series_display_order_entries_group_name_check CHECK ((octet_length(group_name) <= 512)),
    CONSTRAINT series_display_order_entries_group_order_check CHECK (((group_order >= 0) AND (group_order <= 2000))),
    CONSTRAINT series_display_order_entries_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 1999))),
    CONSTRAINT series_display_order_entries_provider_episode_id_check CHECK ((provider_episode_id ~ '^[1-9][0-9]{0,18}$'::text)),
    CONSTRAINT series_display_order_entries_season_number_check CHECK (((season_number >= 0) AND (season_number <= 9999)))
);


--
-- Name: series_display_orders; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE series_display_orders (
    series_id text NOT NULL,
    revision bigint NOT NULL,
    display_order text NOT NULL,
    provider_series_id text DEFAULT ''::text NOT NULL,
    provider_group_id text DEFAULT ''::text NOT NULL,
    group_name text DEFAULT ''::text NOT NULL,
    mapping_sha256 text DEFAULT ''::text NOT NULL,
    entry_count integer NOT NULL,
    last_edited_by text NOT NULL,
    fetched_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT series_display_orders_check CHECK ((((display_order = 'Aired'::text) AND (provider_series_id = ''::text) AND (provider_group_id = ''::text) AND (entry_count = 0) AND (mapping_sha256 = ''::text) AND (fetched_at IS NULL)) OR ((display_order <> 'Aired'::text) AND (provider_series_id ~ '^[1-9][0-9]{0,18}$'::text) AND (provider_group_id <> ''::text) AND (entry_count > 0) AND (mapping_sha256 <> ''::text) AND (fetched_at IS NOT NULL)))),
    CONSTRAINT series_display_orders_display_order_check CHECK ((display_order = ANY (ARRAY['Aired'::text, 'Dvd'::text, 'Absolute'::text]))),
    CONSTRAINT series_display_orders_entry_count_check CHECK (((entry_count >= 0) AND (entry_count <= 2000))),
    CONSTRAINT series_display_orders_group_name_check CHECK ((octet_length(group_name) <= 512)),
    CONSTRAINT series_display_orders_last_edited_by_check CHECK (((octet_length(last_edited_by) >= 1) AND (octet_length(last_edited_by) <= 256))),
    CONSTRAINT series_display_orders_mapping_sha256_check CHECK (((mapping_sha256 = ''::text) OR (mapping_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT series_display_orders_provider_group_id_check CHECK ((octet_length(provider_group_id) <= 128)),
    CONSTRAINT series_display_orders_provider_series_id_check CHECK ((octet_length(provider_series_id) <= 32)),
    CONSTRAINT series_display_orders_revision_check CHECK ((revision > 0))
);


--
-- Name: series_episode_rosters; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE series_episode_rosters (
    series_id text NOT NULL,
    revision bigint NOT NULL,
    state text NOT NULL,
    source_key text NOT NULL,
    source_label text NOT NULL,
    source_revision text NOT NULL,
    parser_version integer NOT NULL,
    payload_sha256 text NOT NULL,
    last_edited_by text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT series_episode_rosters_last_edited_by_check CHECK (((octet_length(last_edited_by) >= 1) AND (octet_length(last_edited_by) <= 256))),
    CONSTRAINT series_episode_rosters_parser_version_check CHECK ((parser_version = 1)),
    CONSTRAINT series_episode_rosters_payload_sha256_check CHECK ((payload_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT series_episode_rosters_revision_check CHECK ((revision > 0)),
    CONSTRAINT series_episode_rosters_source_key_check CHECK (((octet_length(source_key) >= 1) AND (octet_length(source_key) <= 128))),
    CONSTRAINT series_episode_rosters_source_label_check CHECK ((octet_length(source_label) <= 256)),
    CONSTRAINT series_episode_rosters_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 128))),
    CONSTRAINT series_episode_rosters_state_check CHECK ((state = ANY (ARRAY['active'::text, 'withdrawn'::text])))
);


--
-- Name: server_policy_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE server_policy_settings (
    id smallint NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    enable_remote_access boolean DEFAULT true NOT NULL,
    local_network_subnets text[] DEFAULT ARRAY['10.0.0.0/8'::text, '172.16.0.0/12'::text, '192.168.0.0/16'::text, '169.254.0.0/16'::text, 'fc00::/7'::text, 'fe80::/10'::text] NOT NULL,
    ui_culture text DEFAULT 'zh-CN'::text NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT server_policy_settings_id_check CHECK ((id = 1)),
    CONSTRAINT server_policy_settings_local_network_subnets_check CHECK (((cardinality(local_network_subnets) <= 32) AND (array_position(local_network_subnets, NULL::text) IS NULL) AND (octet_length((local_network_subnets)::text) <= 4096))),
    CONSTRAINT server_policy_settings_revision_check CHECK ((revision > 0)),
    CONSTRAINT server_policy_settings_ui_culture_check CHECK ((ui_culture = ANY (ARRAY['zh-CN'::text, 'en-US'::text])))
);


--
-- Name: server_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE server_settings (
    key text NOT NULL,
    value text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE sessions (
    id text NOT NULL,
    user_id text,
    token_hash bytea NOT NULL,
    kind text NOT NULL,
    client_name text DEFAULT ''::text NOT NULL,
    device_id text DEFAULT ''::text NOT NULL,
    device_name text DEFAULT ''::text NOT NULL,
    client_version text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    client_capabilities jsonb DEFAULT '{}'::jsonb NOT NULL,
    device_registry_id bigint,
    local_auth boolean DEFAULT false NOT NULL,
    CONSTRAINT sessions_check CHECK ((expires_at > created_at)),
    CONSTRAINT sessions_client_capabilities_object CHECK ((jsonb_typeof(client_capabilities) = 'object'::text)),
    CONSTRAINT sessions_client_capabilities_size CHECK ((octet_length((client_capabilities)::text) <= 131072)),
    CONSTRAINT sessions_credential_scope_check CHECK ((((kind = ANY (ARRAY['admin'::text, 'emby'::text])) AND (user_id IS NOT NULL) AND (expires_at IS NOT NULL)) OR ((kind = 'application_key'::text) AND (user_id IS NULL) AND (expires_at IS NULL)))),
    CONSTRAINT sessions_device_registry_scope_check CHECK (((device_registry_id IS NULL) OR (kind = 'emby'::text))),
    CONSTRAINT sessions_kind_check CHECK ((kind = ANY (ARRAY['admin'::text, 'emby'::text, 'application_key'::text]))),
    CONSTRAINT sessions_local_auth_check CHECK (((NOT local_auth) OR (kind = 'emby'::text))),
    CONSTRAINT sessions_token_hash_check CHECK ((octet_length(token_hash) = 32))
);


--
-- Name: subtitle_timeline_queue; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE subtitle_timeline_queue (
    item_id text NOT NULL,
    operation_id text DEFAULT md5(((random())::text || (clock_timestamp())::text)) NOT NULL,
    requested_revision bigint DEFAULT 1 NOT NULL,
    completed_revision bigint DEFAULT 0 NOT NULL,
    claimed_revision bigint DEFAULT 0 NOT NULL,
    force boolean DEFAULT false NOT NULL,
    manual boolean DEFAULT false NOT NULL,
    actor_user_id text DEFAULT ''::text NOT NULL,
    actor_session_id text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    run_id text DEFAULT ''::text NOT NULL,
    child_id text DEFAULT ''::text NOT NULL,
    source_revision text DEFAULT ''::text NOT NULL,
    reused boolean DEFAULT false NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    requested_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT subtitle_timeline_queue_actor_session_id_check CHECK ((octet_length(actor_session_id) <= 128)),
    CONSTRAINT subtitle_timeline_queue_actor_user_id_check CHECK ((octet_length(actor_user_id) <= 128)),
    CONSTRAINT subtitle_timeline_queue_check CHECK (((completed_revision >= 0) AND (completed_revision <= requested_revision))),
    CONSTRAINT subtitle_timeline_queue_check1 CHECK (((claimed_revision >= 0) AND (claimed_revision <= requested_revision))),
    CONSTRAINT subtitle_timeline_queue_check2 CHECK (((state <> 'running'::text) OR ((run_id <> ''::text) AND (child_id <> ''::text) AND (claimed_revision > 0)))),
    CONSTRAINT subtitle_timeline_queue_check3 CHECK (((manual AND (actor_user_id <> ''::text) AND (actor_session_id <> ''::text)) OR ((NOT manual) AND (actor_user_id = ''::text) AND (actor_session_id = ''::text)))),
    CONSTRAINT subtitle_timeline_queue_check4 CHECK (((NOT force) OR manual)),
    CONSTRAINT subtitle_timeline_queue_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT subtitle_timeline_queue_operation_id_check CHECK ((operation_id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT subtitle_timeline_queue_requested_revision_check CHECK ((requested_revision > 0)),
    CONSTRAINT subtitle_timeline_queue_source_revision_check CHECK ((octet_length(source_revision) <= 256)),
    CONSTRAINT subtitle_timeline_queue_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'running'::text, 'ready'::text, 'failed'::text, 'cancelled'::text])))
);


--
-- Name: subtitle_timeline_requests; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE subtitle_timeline_requests (
    request_id text NOT NULL,
    fingerprint text NOT NULL,
    queued bigint NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT subtitle_timeline_requests_fingerprint_check CHECK ((fingerprint ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT subtitle_timeline_requests_queued_check CHECK ((queued >= 0)),
    CONSTRAINT subtitle_timeline_requests_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128)))
);


--
-- Name: task_definitions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_definitions (
    id text NOT NULL,
    key text NOT NULL,
    emby_key text DEFAULT ''::text NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    category text DEFAULT ''::text NOT NULL,
    is_hidden boolean DEFAULT false NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    schedule_timezone text DEFAULT 'UTC'::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT task_definitions_category_check CHECK ((octet_length(category) <= 128)),
    CONSTRAINT task_definitions_description_check CHECK ((octet_length(description) <= 2048)),
    CONSTRAINT task_definitions_emby_key_check CHECK ((octet_length(emby_key) <= 128)),
    CONSTRAINT task_definitions_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT task_definitions_key_check CHECK (((octet_length(key) >= 1) AND (octet_length(key) <= 128))),
    CONSTRAINT task_definitions_name_check CHECK (((octet_length(name) >= 1) AND (octet_length(name) <= 256))),
    CONSTRAINT task_definitions_revision_check CHECK ((revision > 0)),
    CONSTRAINT task_definitions_schedule_timezone_check CHECK (((octet_length(schedule_timezone) >= 1) AND (octet_length(schedule_timezone) <= 128)))
);


--
-- Name: task_event_library_scopes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_event_library_scopes (
    event_name text NOT NULL,
    library_id text NOT NULL,
    event_sequence bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT task_event_library_scopes_event_sequence_check CHECK ((event_sequence > 0))
);


--
-- Name: task_event_scope_cursors; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_event_scope_cursors (
    event_name text NOT NULL,
    global_sequence bigint DEFAULT 0 NOT NULL,
    scoped_sequence bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT task_event_scope_cursors_global_sequence_check CHECK ((global_sequence >= 0)),
    CONSTRAINT task_event_scope_cursors_scoped_sequence_check CHECK ((scoped_sequence >= 0))
);


--
-- Name: task_occurrences; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_occurrences (
    id text NOT NULL,
    task_id text NOT NULL,
    trigger_id text NOT NULL,
    schedule_revision bigint NOT NULL,
    due_at timestamp with time zone NOT NULL,
    last_due_at timestamp with time zone,
    occurrence_count bigint DEFAULT 1 NOT NULL,
    disposition text NOT NULL,
    run_id text,
    observed_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT task_occurrences_check CHECK (((last_due_at IS NULL) OR (last_due_at >= due_at))),
    CONSTRAINT task_occurrences_check1 CHECK (((disposition = 'missed'::text) OR ((run_id IS NOT NULL) AND (occurrence_count = 1)))),
    CONSTRAINT task_occurrences_check2 CHECK (((disposition <> 'missed'::text) OR (run_id IS NULL))),
    CONSTRAINT task_occurrences_disposition_check CHECK ((disposition = ANY (ARRAY['admitted'::text, 'overlap'::text, 'missed'::text]))),
    CONSTRAINT task_occurrences_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT task_occurrences_occurrence_count_check CHECK ((occurrence_count > 0)),
    CONSTRAINT task_occurrences_schedule_revision_check CHECK ((schedule_revision > 0))
);


--
-- Name: task_run_children; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_run_children (
    id text NOT NULL,
    run_id text NOT NULL,
    library_id text NOT NULL,
    library_name text NOT NULL,
    ordinal integer NOT NULL,
    state text DEFAULT 'waiting'::text NOT NULL,
    scan_job_id text,
    scanned bigint DEFAULT 0 NOT NULL,
    added bigint DEFAULT 0 NOT NULL,
    updated bigint DEFAULT 0 NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    error_message text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    executor_token text,
    analysis_scope_key text DEFAULT ''::text NOT NULL,
    seek_not_before timestamp with time zone,
    seek_publish_retries smallint DEFAULT 0 NOT NULL,
    CONSTRAINT task_children_execution_kind CHECK (((executor_token IS NULL) OR ((scan_job_id IS NULL) AND (state <> 'waiting'::text)))),
    CONSTRAINT task_children_execution_reference CHECK (((state <> ALL (ARRAY['queued'::text, 'running'::text])) OR (scan_job_id IS NOT NULL) OR (executor_token IS NOT NULL))),
    CONSTRAINT task_children_seek_waiting CHECK (((seek_not_before IS NULL) OR (state = 'waiting'::text))),
    CONSTRAINT task_run_children_added_check CHECK ((added >= 0)),
    CONSTRAINT task_run_children_analysis_scope_key_check CHECK ((octet_length(analysis_scope_key) <= 256)),
    CONSTRAINT task_run_children_check CHECK (((state = ANY (ARRAY['waiting'::text, 'queued'::text, 'running'::text])) = (finished_at IS NULL))),
    CONSTRAINT task_run_children_check2 CHECK (((state <> 'running'::text) OR (started_at IS NOT NULL))),
    CONSTRAINT task_run_children_check3 CHECK (((state <> 'waiting'::text) OR ((scan_job_id IS NULL) AND (started_at IS NULL)))),
    CONSTRAINT task_run_children_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT task_run_children_error_message_check CHECK ((octet_length(error_message) <= 2048)),
    CONSTRAINT task_run_children_executor_token_check CHECK (((executor_token IS NULL) OR (executor_token ~ '^[0-9a-f]{32}$'::text))),
    CONSTRAINT task_run_children_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT task_run_children_ordinal_check CHECK ((ordinal >= 0)),
    CONSTRAINT task_run_children_scanned_check CHECK ((scanned >= 0)),
    CONSTRAINT task_run_children_seek_publish_retries_check CHECK (((seek_publish_retries >= 0) AND (seek_publish_retries <= 3))),
    CONSTRAINT task_run_children_state_check CHECK ((state = ANY (ARRAY['waiting'::text, 'queued'::text, 'running'::text, 'completed'::text, 'failed'::text, 'cancelled'::text, 'unavailable'::text, 'interrupted'::text]))),
    CONSTRAINT task_run_children_updated_check CHECK ((updated >= 0))
);


--
-- Name: task_run_requests; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_run_requests (
    task_id text NOT NULL,
    request_id text NOT NULL,
    run_id text NOT NULL,
    fingerprint bytea NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT task_run_requests_fingerprint_check CHECK ((octet_length(fingerprint) = 32)),
    CONSTRAINT task_run_requests_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128)))
);


--
-- Name: task_runs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_runs (
    id text NOT NULL,
    task_id text NOT NULL,
    state text NOT NULL,
    source text NOT NULL,
    request_id text,
    request_fingerprint bytea,
    actor_user_id text DEFAULT ''::text NOT NULL,
    actor_session_id text DEFAULT ''::text NOT NULL,
    actor_kind text DEFAULT ''::text NOT NULL,
    task_key text NOT NULL,
    task_emby_key text DEFAULT ''::text NOT NULL,
    task_name text NOT NULL,
    trigger_id text,
    trigger_revision bigint,
    scheduled_for timestamp with time zone,
    max_runtime_ticks bigint,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    started_at timestamp with time zone,
    deadline_at timestamp with time zone,
    stop_requested_at timestamp with time zone,
    stop_reason text DEFAULT ''::text NOT NULL,
    finished_at timestamp with time zone,
    error_code text DEFAULT ''::text NOT NULL,
    error_message text DEFAULT ''::text NOT NULL,
    total_children bigint DEFAULT 0 NOT NULL,
    terminal_children bigint DEFAULT 0 NOT NULL,
    completed_children bigint DEFAULT 0 NOT NULL,
    failed_children bigint DEFAULT 0 NOT NULL,
    cancelled_children bigint DEFAULT 0 NOT NULL,
    interrupted_children bigint DEFAULT 0 NOT NULL,
    unavailable_children bigint DEFAULT 0 NOT NULL,
    scanned bigint DEFAULT 0 NOT NULL,
    added bigint DEFAULT 0 NOT NULL,
    updated bigint DEFAULT 0 NOT NULL,
    analysis_input jsonb,
    analysis_config_fingerprint text DEFAULT ''::text NOT NULL,
    actor_application_key_id bigint DEFAULT 0 NOT NULL,
    actor_client_session_id text DEFAULT ''::text NOT NULL,
    actor_peer_ip text DEFAULT ''::text NOT NULL,
    CONSTRAINT task_runs_actor_application_key_id_check CHECK ((actor_application_key_id >= 0)),
    CONSTRAINT task_runs_actor_client_session_id_check CHECK ((octet_length(actor_client_session_id) <= 256)),
    CONSTRAINT task_runs_actor_peer_ip_check CHECK ((octet_length(actor_peer_ip) <= 256)),
    CONSTRAINT task_runs_added_check CHECK ((added >= 0)),
    CONSTRAINT task_runs_analysis_authority_check CHECK (((task_key <> ALL (ARRAY['media.intro_analysis'::text, 'media.preview_generation'::text, 'media.credits_analysis'::text])) OR ((source = 'manual'::text) AND (actor_kind = 'admin'::text) AND (actor_user_id <> ''::text) AND (actor_session_id <> ''::text) AND (actor_application_key_id = 0) AND (actor_client_session_id = ''::text)) OR ((source = 'compatibility'::text) AND (actor_session_id <> ''::text) AND (((actor_kind = 'emby'::text) AND (actor_user_id <> ''::text) AND (actor_application_key_id = 0) AND (actor_client_session_id = ''::text)) OR ((actor_kind = 'application_key'::text) AND (actor_user_id = ''::text) AND (actor_application_key_id > 0) AND (actor_client_session_id <> ''::text)))) OR ((source = ANY (ARRAY['schedule'::text, 'startup'::text, 'system_event'::text])) AND (actor_kind = 'system'::text) AND (actor_user_id = ''::text) AND (actor_session_id = ''::text) AND (actor_application_key_id = 0) AND (actor_client_session_id = ''::text) AND (actor_peer_ip = ''::text)))),
    CONSTRAINT task_runs_analysis_input_check CHECK ((((task_key <> ALL (ARRAY['media.intro_analysis'::text, 'media.preview_generation'::text, 'media.credits_analysis'::text])) AND (analysis_input IS NULL) AND (analysis_config_fingerprint = ''::text)) OR ((task_key = ANY (ARRAY['media.intro_analysis'::text, 'media.preview_generation'::text, 'media.credits_analysis'::text])) AND (analysis_input IS NOT NULL) AND (jsonb_typeof(analysis_input) = 'object'::text) AND (octet_length((analysis_input)::text) <= 65536) AND ((((analysis_input - 'LibraryIds'::text) - 'ItemIds'::text) - 'Force'::text) = '{}'::jsonb) AND ((NOT (analysis_input ? 'LibraryIds'::text)) OR (jsonb_typeof((analysis_input -> 'LibraryIds'::text)) = 'array'::text)) AND ((NOT (analysis_input ? 'ItemIds'::text)) OR (jsonb_typeof((analysis_input -> 'ItemIds'::text)) = 'array'::text)) AND ((NOT (analysis_input ? 'Force'::text)) OR (jsonb_typeof((analysis_input -> 'Force'::text)) = 'boolean'::text)) AND (analysis_config_fingerprint ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT task_runs_cancelled_children_check CHECK ((cancelled_children >= 0)),
    CONSTRAINT task_runs_check CHECK (((request_id IS NULL) = (request_fingerprint IS NULL))),
    CONSTRAINT task_runs_check1 CHECK (((state = ANY (ARRAY['pending'::text, 'running'::text, 'stopping'::text])) = (finished_at IS NULL))),
    CONSTRAINT task_runs_check2 CHECK (((state <> 'running'::text) OR (started_at IS NOT NULL))),
    CONSTRAINT task_runs_check3 CHECK (((state <> 'stopping'::text) OR (stop_requested_at IS NOT NULL))),
    CONSTRAINT task_runs_check4 CHECK (((stop_requested_at IS NULL) = (stop_reason = ''::text))),
    CONSTRAINT task_runs_check5 CHECK (((deadline_at IS NULL) OR (started_at IS NOT NULL))),
    CONSTRAINT task_runs_check6 CHECK ((terminal_children <= total_children)),
    CONSTRAINT task_runs_check7 CHECK ((terminal_children = ((((completed_children + failed_children) + cancelled_children) + interrupted_children) + unavailable_children))),
    CONSTRAINT task_runs_completed_children_check CHECK ((completed_children >= 0)),
    CONSTRAINT task_runs_error_code_check CHECK ((octet_length(error_code) <= 128)),
    CONSTRAINT task_runs_error_message_check CHECK ((octet_length(error_message) <= 2048)),
    CONSTRAINT task_runs_failed_children_check CHECK ((failed_children >= 0)),
    CONSTRAINT task_runs_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT task_runs_interrupted_children_check CHECK ((interrupted_children >= 0)),
    CONSTRAINT task_runs_max_runtime_ticks_check CHECK (((max_runtime_ticks > 0) AND (max_runtime_ticks <= '92233720368547758'::bigint))),
    CONSTRAINT task_runs_request_fingerprint_check CHECK ((octet_length(request_fingerprint) = 32)),
    CONSTRAINT task_runs_request_id_check CHECK (((octet_length(request_id) >= 1) AND (octet_length(request_id) <= 128))),
    CONSTRAINT task_runs_scanned_check CHECK ((scanned >= 0)),
    CONSTRAINT task_runs_source_check CHECK ((source = ANY (ARRAY['manual'::text, 'compatibility'::text, 'schedule'::text, 'startup'::text, 'system_event'::text]))),
    CONSTRAINT task_runs_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'running'::text, 'stopping'::text, 'completed'::text, 'failed'::text, 'cancelled'::text, 'interrupted'::text]))),
    CONSTRAINT task_runs_stop_reason_check CHECK ((stop_reason = ANY (ARRAY[''::text, 'administrator'::text, 'max_runtime'::text, 'shutdown'::text]))),
    CONSTRAINT task_runs_terminal_children_check CHECK ((terminal_children >= 0)),
    CONSTRAINT task_runs_total_children_check CHECK ((total_children >= 0)),
    CONSTRAINT task_runs_trigger_revision_check CHECK ((trigger_revision > 0)),
    CONSTRAINT task_runs_trigger_source_check CHECK ((((source = ANY (ARRAY['manual'::text, 'compatibility'::text])) AND (trigger_id IS NULL) AND (trigger_revision IS NULL) AND (scheduled_for IS NULL)) OR ((source = ANY (ARRAY['schedule'::text, 'startup'::text, 'system_event'::text])) AND (trigger_id IS NOT NULL) AND (trigger_revision IS NOT NULL) AND (scheduled_for IS NOT NULL)))),
    CONSTRAINT task_runs_unavailable_children_check CHECK ((unavailable_children >= 0)),
    CONSTRAINT task_runs_updated_check CHECK ((updated >= 0))
);


--
-- Name: task_system_event_receipts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_system_event_receipts (
    trigger_id text NOT NULL,
    task_id text NOT NULL,
    schedule_revision bigint NOT NULL,
    system_event text NOT NULL,
    first_sequence bigint NOT NULL,
    last_sequence bigint NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    run_id text NOT NULL,
    disposition text NOT NULL,
    CONSTRAINT task_system_event_receipts_check CHECK ((last_sequence >= first_sequence)),
    CONSTRAINT task_system_event_receipts_disposition_check CHECK ((disposition = ANY (ARRAY['admitted'::text, 'overlap'::text]))),
    CONSTRAINT task_system_event_receipts_first_sequence_check CHECK ((first_sequence > 0)),
    CONSTRAINT task_system_event_receipts_schedule_revision_check CHECK ((schedule_revision > 0))
);


--
-- Name: task_system_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_system_events (
    name text NOT NULL,
    sequence bigint DEFAULT 0 NOT NULL,
    occurred_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    lifecycle_key text DEFAULT ''::text NOT NULL,
    CONSTRAINT task_system_events_check CHECK (((name = 'ServerStarted'::text) OR (lifecycle_key = ''::text))),
    CONSTRAINT task_system_events_lifecycle_key_check CHECK ((octet_length(lifecycle_key) <= 128)),
    CONSTRAINT task_system_events_name_check CHECK ((name = ANY (ARRAY['ServerStarted'::text, 'LibraryChanged'::text, 'ConfigurationChanged'::text, 'IntroAnalysisRequested'::text, 'PreviewGenerationRequested'::text, 'BackgroundPreviewGenerationRequested'::text, 'AudioWaveformGenerationRequested'::text, 'CreditsAnalysisRequested'::text, 'SubtitleTimelineGenerationRequested'::text, 'OnlineImagesRequested'::text, 'LocalMetadataIngestRequested'::text, 'OnlineMetadataIngestRequested'::text, 'VideoSeekIngestRequested'::text, 'DolbyVisionVerificationRequested'::text, 'NFORecoveryRequested'::text]))),
    CONSTRAINT task_system_events_sequence_check CHECK ((sequence >= 0))
);


--
-- Name: task_triggers; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE task_triggers (
    id text NOT NULL,
    task_id text NOT NULL,
    schedule_revision bigint NOT NULL,
    "position" integer NOT NULL,
    kind text NOT NULL,
    interval_ticks bigint,
    anchor_at timestamp with time zone,
    time_of_day_ticks bigint,
    day_of_week smallint,
    timezone text,
    max_runtime_ticks bigint,
    next_fire_at timestamp with time zone,
    last_due_at timestamp with time zone,
    calculation_error text DEFAULT ''::text NOT NULL,
    retired_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    system_event text,
    last_event_sequence bigint DEFAULT 0 NOT NULL,
    CONSTRAINT task_triggers_calculation_error_check CHECK ((octet_length(calculation_error) <= 128)),
    CONSTRAINT task_triggers_day_of_week_check CHECK (((day_of_week >= 0) AND (day_of_week <= 6))),
    CONSTRAINT task_triggers_id_check CHECK ((id ~ '^[0-9a-f]{32}$'::text)),
    CONSTRAINT task_triggers_interval_ticks_check CHECK (((interval_ticks > 0) AND (interval_ticks <= '92233720368547758'::bigint))),
    CONSTRAINT task_triggers_kind_check CHECK ((kind = ANY (ARRAY['interval'::text, 'daily'::text, 'weekly'::text, 'startup'::text, 'system_event'::text]))),
    CONSTRAINT task_triggers_last_event_sequence_check CHECK ((last_event_sequence >= 0)),
    CONSTRAINT task_triggers_max_runtime_ticks_check CHECK (((max_runtime_ticks > 0) AND (max_runtime_ticks <= '92233720368547758'::bigint))),
    CONSTRAINT task_triggers_position_check CHECK ((("position" >= 0) AND ("position" <= 31))),
    CONSTRAINT task_triggers_schedule_revision_check CHECK ((schedule_revision > 0)),
    CONSTRAINT task_triggers_shape_check CHECK ((((kind = 'interval'::text) AND (interval_ticks IS NOT NULL) AND (anchor_at IS NOT NULL) AND (time_of_day_ticks IS NULL) AND (day_of_week IS NULL) AND (timezone IS NULL) AND (system_event IS NULL)) OR ((kind = 'daily'::text) AND (time_of_day_ticks IS NOT NULL) AND (timezone IS NOT NULL) AND (day_of_week IS NULL) AND (interval_ticks IS NULL) AND (anchor_at IS NULL) AND (system_event IS NULL)) OR ((kind = 'weekly'::text) AND (time_of_day_ticks IS NOT NULL) AND (timezone IS NOT NULL) AND (day_of_week IS NOT NULL) AND (interval_ticks IS NULL) AND (anchor_at IS NULL) AND (system_event IS NULL)) OR ((kind = 'startup'::text) AND (interval_ticks IS NULL) AND (anchor_at IS NULL) AND (time_of_day_ticks IS NULL) AND (day_of_week IS NULL) AND (timezone IS NULL) AND (system_event IS NULL)) OR ((kind = 'system_event'::text) AND (system_event IS NOT NULL) AND (next_fire_at IS NULL) AND (interval_ticks IS NULL) AND (anchor_at IS NULL) AND (time_of_day_ticks IS NULL) AND (day_of_week IS NULL) AND (timezone IS NULL)))),
    CONSTRAINT task_triggers_system_event_check CHECK ((system_event = ANY (ARRAY['ServerStarted'::text, 'LibraryChanged'::text, 'ConfigurationChanged'::text, 'IntroAnalysisRequested'::text, 'PreviewGenerationRequested'::text, 'BackgroundPreviewGenerationRequested'::text, 'AudioWaveformGenerationRequested'::text, 'CreditsAnalysisRequested'::text, 'SubtitleTimelineGenerationRequested'::text, 'OnlineImagesRequested'::text, 'LocalMetadataIngestRequested'::text, 'OnlineMetadataIngestRequested'::text, 'VideoSeekIngestRequested'::text, 'DolbyVisionVerificationRequested'::text, 'NFORecoveryRequested'::text]))),
    CONSTRAINT task_triggers_time_of_day_ticks_check CHECK (((time_of_day_ticks >= 0) AND (time_of_day_ticks < '864000000000'::bigint))),
    CONSTRAINT task_triggers_timezone_check CHECK (((octet_length(timezone) >= 1) AND (octet_length(timezone) <= 128)))
);


--
-- Name: theme_owner_ids; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE theme_owner_ids (
    id bigint NOT NULL,
    item_id text,
    virtual_root boolean DEFAULT false NOT NULL,
    CONSTRAINT theme_owner_ids_id_check CHECK ((id > 0)),
    CONSTRAINT theme_owner_ids_kind_check CHECK (((virtual_root AND (item_id IS NULL)) OR ((NOT virtual_root) AND (item_id IS NOT NULL))))
);


--
-- Name: theme_owner_ids_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE theme_owner_ids ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME theme_owner_ids_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: theme_reserved_paths; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE theme_reserved_paths (
    root_id text NOT NULL,
    relative_path text NOT NULL COLLATE pg_catalog."C",
    is_directory boolean NOT NULL,
    CONSTRAINT theme_reserved_paths_canonical_check CHECK (((relative_path <> ''::text) AND (POSITION((chr(92)) IN (relative_path)) = 0) AND (NOT (string_to_array(relative_path, '/'::text) && ARRAY[''::text, '.'::text, '..'::text]))))
);


--
-- Name: user_activity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE user_activity (
    user_id text NOT NULL,
    last_login_at timestamp with time zone,
    last_activity_at timestamp with time zone,
    CONSTRAINT user_activity_check CHECK (((last_login_at IS NULL) OR ((last_activity_at IS NOT NULL) AND (last_activity_at >= last_login_at)))),
    CONSTRAINT user_activity_last_activity_at_check CHECK (((last_activity_at IS NULL) OR ((last_activity_at >= '0001-01-01 08:05:43+08:05:43'::timestamp with time zone) AND (last_activity_at < '10000-01-01 08:00:00+08'::timestamp with time zone)))),
    CONSTRAINT user_activity_last_login_at_check CHECK (((last_login_at IS NULL) OR ((last_login_at >= '0001-01-01 08:05:43+08:05:43'::timestamp with time zone) AND (last_login_at < '10000-01-01 08:00:00+08'::timestamp with time zone))))
);


--
-- Name: user_item_data; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE user_item_data (
    user_id text NOT NULL,
    item_id text NOT NULL,
    playback_position_ticks bigint DEFAULT 0 NOT NULL,
    play_count integer DEFAULT 0 NOT NULL,
    is_favorite boolean DEFAULT false NOT NULL,
    played boolean DEFAULT false NOT NULL,
    last_played_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    hide_from_resume boolean DEFAULT false NOT NULL,
    rating double precision,
    likes boolean,
    remembered_media_source_id text DEFAULT ''::text NOT NULL,
    remembered_media_stamp text DEFAULT ''::text NOT NULL,
    remembered_audio_stream_index integer,
    remembered_subtitle_stream_index integer,
    CONSTRAINT user_item_data_last_played_at_check CHECK (((last_played_at IS NULL) OR ((last_played_at >= '0001-01-01 08:05:43+08:05:43'::timestamp with time zone) AND (last_played_at < '10000-01-01 08:00:00+08'::timestamp with time zone)))),
    CONSTRAINT user_item_data_play_count_check CHECK ((play_count >= 0)),
    CONSTRAINT user_item_data_playback_position_ticks_check CHECK ((playback_position_ticks >= 0)),
    CONSTRAINT user_item_data_rating_check CHECK (((rating >= (0)::double precision) AND (rating <= (10)::double precision))),
    CONSTRAINT user_item_data_remembered_audio_stream_index_check CHECK ((remembered_audio_stream_index >= 0)),
    CONSTRAINT user_item_data_remembered_media_source_id_check CHECK ((octet_length(remembered_media_source_id) <= 256)),
    CONSTRAINT user_item_data_remembered_media_stamp_check CHECK (((remembered_media_stamp = ''::text) OR (remembered_media_stamp ~ '^[0-9a-f]{32}$'::text))),
    CONSTRAINT user_item_data_remembered_subtitle_stream_index_check CHECK ((remembered_subtitle_stream_index >= '-1'::integer))
);


--
-- Name: user_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE user_settings (
    user_id text NOT NULL,
    settings jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT user_settings_settings_check CHECK (((jsonb_typeof(settings) = 'object'::text) AND (octet_length((settings)::text) <= 262144)))
);


--
-- Name: users; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE users (
    id text NOT NULL,
    name text NOT NULL,
    normalized_name text NOT NULL,
    password_hash text NOT NULL,
    has_password boolean DEFAULT true NOT NULL,
    is_administrator boolean DEFAULT false NOT NULL,
    is_disabled boolean DEFAULT false NOT NULL,
    policy jsonb DEFAULT '{}'::jsonb NOT NULL,
    configuration jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    management_revision bigint DEFAULT 1 NOT NULL,
    configuration_revision bigint DEFAULT 1 NOT NULL,
    local_password_hash text,
    profile_pin_ciphertext bytea,
    local_credentials_revision bigint DEFAULT 1 NOT NULL,
    local_password_failures integer DEFAULT 0 NOT NULL,
    local_password_blocked_until timestamp with time zone,
    CONSTRAINT users_configuration_revision_check CHECK ((configuration_revision > 0)),
    CONSTRAINT users_local_credentials_revision_check CHECK ((local_credentials_revision > 0)),
    CONSTRAINT users_local_password_failures_check CHECK (((local_password_failures >= 0) AND (local_password_failures <= 5))),
    CONSTRAINT users_local_password_hash_check CHECK (((local_password_hash IS NULL) OR (local_password_hash ~ '^\$2[aby]\$10\$[./A-Za-z0-9]{53}$'::text))),
    CONSTRAINT users_management_revision_check CHECK ((management_revision > 0)),
    CONSTRAINT users_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 128))),
    CONSTRAINT users_profile_pin_ciphertext_check CHECK (((profile_pin_ciphertext IS NULL) OR (octet_length(profile_pin_ciphertext) = 36)))
);


--
-- Name: video_seek_ingest; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE video_seek_ingest (
    item_id text NOT NULL,
    scan_job_id text NOT NULL,
    source_revision text NOT NULL,
    index_version integer NOT NULL,
    retry_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    indexes jsonb,
    queued_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    first_completed_at timestamp with time zone,
    CONSTRAINT video_seek_ingest_check CHECK (((indexes IS NULL) OR (retry_at = 'infinity'::timestamp with time zone))),
    CONSTRAINT video_seek_ingest_index_version_check CHECK ((index_version > 0)),
    CONSTRAINT video_seek_ingest_indexes_check CHECK (((jsonb_typeof(indexes) = 'array'::text) AND (octet_length((indexes)::text) <= 2097152))),
    CONSTRAINT video_seek_ingest_source_revision_check CHECK (((octet_length(source_revision) >= 1) AND (octet_length(source_revision) <= 128)))
);


--
-- Name: runtime_invalidation_epochs auth_epoch; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY runtime_invalidation_epochs ALTER COLUMN auth_epoch SET DEFAULT nextval('runtime_invalidation_epochs_auth_epoch_seq'::regclass);


--
-- Name: runtime_invalidation_epochs catalog_epoch; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY runtime_invalidation_epochs ALTER COLUMN catalog_epoch SET DEFAULT nextval('runtime_invalidation_epochs_catalog_epoch_seq'::regclass);


--
-- Name: activity_entries activity_entries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY activity_entries
    ADD CONSTRAINT activity_entries_pkey PRIMARY KEY (id);


--
-- Name: admin_notification_deliveries admin_notification_deliveries_destination_id_source_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY admin_notification_deliveries
    ADD CONSTRAINT admin_notification_deliveries_destination_id_source_key_key UNIQUE (destination_id, source_key);


--
-- Name: admin_notification_deliveries admin_notification_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY admin_notification_deliveries
    ADD CONSTRAINT admin_notification_deliveries_pkey PRIMARY KEY (id);


--
-- Name: admin_notification_destinations admin_notification_destinations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY admin_notification_destinations
    ADD CONSTRAINT admin_notification_destinations_pkey PRIMARY KEY (id);


--
-- Name: analysis_credits_detection_sources analysis_credits_detection_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_credits_detection_sources
    ADD CONSTRAINT analysis_credits_detection_sources_pkey PRIMARY KEY (item_id, source_item_id);


--
-- Name: analysis_credits_detections analysis_credits_detections_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_credits_detections
    ADD CONSTRAINT analysis_credits_detections_pkey PRIMARY KEY (item_id);


--
-- Name: analysis_detection_sources analysis_detection_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_detection_sources
    ADD CONSTRAINT analysis_detection_sources_pkey PRIMARY KEY (item_id, source_item_id);


--
-- Name: analysis_detections analysis_detections_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_detections
    ADD CONSTRAINT analysis_detections_pkey PRIMARY KEY (item_id);


--
-- Name: analysis_feature_cache analysis_feature_cache_item_id_source_revision_profile_fing_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_feature_cache
    ADD CONSTRAINT analysis_feature_cache_item_id_source_revision_profile_fing_key UNIQUE (item_id, source_revision, profile_fingerprint);


--
-- Name: analysis_feature_cache analysis_feature_cache_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_feature_cache
    ADD CONSTRAINT analysis_feature_cache_pkey PRIMARY KEY (cache_key);


--
-- Name: analysis_intro_audit analysis_intro_audit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_intro_audit
    ADD CONSTRAINT analysis_intro_audit_pkey PRIMARY KEY (id);


--
-- Name: analysis_intro_decisions analysis_intro_decisions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_intro_decisions
    ADD CONSTRAINT analysis_intro_decisions_pkey PRIMARY KEY (item_id);


--
-- Name: analysis_preview_state analysis_preview_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_preview_state
    ADD CONSTRAINT analysis_preview_state_pkey PRIMARY KEY (item_id);


--
-- Name: analysis_previews analysis_previews_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_previews
    ADD CONSTRAINT analysis_previews_pkey PRIMARY KEY (item_id, width);


--
-- Name: analysis_run_profiles analysis_run_profiles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_run_profiles
    ADD CONSTRAINT analysis_run_profiles_pkey PRIMARY KEY (run_id);


--
-- Name: analysis_settings analysis_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_settings
    ADD CONSTRAINT analysis_settings_pkey PRIMARY KEY (id);


--
-- Name: analysis_work analysis_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work
    ADD CONSTRAINT analysis_work_pkey PRIMARY KEY (child_id);


--
-- Name: analysis_work analysis_work_run_id_scope_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work
    ADD CONSTRAINT analysis_work_run_id_scope_key_key UNIQUE (run_id, scope_key);


--
-- Name: analysis_work_sources analysis_work_sources_child_id_position_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work_sources
    ADD CONSTRAINT analysis_work_sources_child_id_position_key UNIQUE (child_id, "position");


--
-- Name: analysis_work_sources analysis_work_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work_sources
    ADD CONSTRAINT analysis_work_sources_pkey PRIMARY KEY (child_id, item_id);


--
-- Name: application_key_clients application_key_clients_credential_id_client_name_device_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_key_clients
    ADD CONSTRAINT application_key_clients_credential_id_client_name_device_id_key UNIQUE (credential_id, client_name, device_id);


--
-- Name: application_key_clients application_key_clients_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_key_clients
    ADD CONSTRAINT application_key_clients_pkey PRIMARY KEY (id);


--
-- Name: application_key_devices application_key_devices_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_key_devices
    ADD CONSTRAINT application_key_devices_pkey PRIMARY KEY (id);


--
-- Name: application_keys application_keys_credential_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_keys
    ADD CONSTRAINT application_keys_credential_id_key UNIQUE (credential_id);


--
-- Name: application_keys application_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_keys
    ADD CONSTRAINT application_keys_pkey PRIMARY KEY (id);


--
-- Name: artwork_images artwork_images_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_images
    ADD CONSTRAINT artwork_images_pkey PRIMARY KEY (state_id, image_type, image_index);


--
-- Name: artwork_state artwork_state_entity_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_entity_id_key UNIQUE (entity_id);


--
-- Name: artwork_state artwork_state_item_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_item_id_key UNIQUE (item_id);


--
-- Name: artwork_state artwork_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_pkey PRIMARY KEY (id);


--
-- Name: artwork_state artwork_state_user_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_user_id_key UNIQUE (user_id);


--
-- Name: audio_timing_ingest audio_timing_ingest_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_timing_ingest
    ADD CONSTRAINT audio_timing_ingest_pkey PRIMARY KEY (item_id);


--
-- Name: audio_waveform_queue audio_waveform_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_waveform_queue
    ADD CONSTRAINT audio_waveform_queue_pkey PRIMARY KEY (item_id);


--
-- Name: audio_waveform_requests audio_waveform_requests_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_waveform_requests
    ADD CONSTRAINT audio_waveform_requests_pkey PRIMARY KEY (request_id);


--
-- Name: background_preview_queue background_preview_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY background_preview_queue
    ADD CONSTRAINT background_preview_queue_pkey PRIMARY KEY (item_id);


--
-- Name: background_preview_requests background_preview_requests_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY background_preview_requests
    ADD CONSTRAINT background_preview_requests_pkey PRIMARY KEY (request_id);


--
-- Name: background_preview_settings background_preview_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY background_preview_settings
    ADD CONSTRAINT background_preview_settings_pkey PRIMARY KEY (id);


--
-- Name: backup_policy backup_policy_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY backup_policy
    ADD CONSTRAINT backup_policy_pkey PRIMARY KEY (id);


--
-- Name: backup_policy_runs backup_policy_runs_backup_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY backup_policy_runs
    ADD CONSTRAINT backup_policy_runs_backup_id_key UNIQUE (backup_id);


--
-- Name: backup_policy_runs backup_policy_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY backup_policy_runs
    ADD CONSTRAINT backup_policy_runs_pkey PRIMARY KEY (run_id);


--
-- Name: backup_publication_receipts backup_publication_receipts_activity_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY backup_publication_receipts
    ADD CONSTRAINT backup_publication_receipts_activity_id_key UNIQUE (activity_id);


--
-- Name: backup_publication_receipts backup_publication_receipts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY backup_publication_receipts
    ADD CONSTRAINT backup_publication_receipts_pkey PRIMARY KEY (backup_id);


--
-- Name: catalog_entities catalog_entities_kind_normalized_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY catalog_entities
    ADD CONSTRAINT catalog_entities_kind_normalized_hash_key UNIQUE (kind, normalized_hash);


--
-- Name: catalog_entities catalog_entities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY catalog_entities
    ADD CONSTRAINT catalog_entities_pkey PRIMARY KEY (id);


--
-- Name: client_playback_references client_playback_references_owner_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_owner_key UNIQUE NULLS NOT DISTINCT (user_id, auth_session_id, application_client_id, device_id, client_nonce);


--
-- Name: client_playback_references client_playback_references_play_session_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_play_session_id_key UNIQUE (play_session_id);


--
-- Name: devices devices_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_pkey PRIMARY KEY (id);


--
-- Name: display_preferences display_preferences_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY display_preferences
    ADD CONSTRAINT display_preferences_pkey PRIMARY KEY (user_id, client, preferences_id);


--
-- Name: dolby_vision_verifications dolby_vision_verifications_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY dolby_vision_verifications
    ADD CONSTRAINT dolby_vision_verifications_pkey PRIMARY KEY (item_id, stream_index);


--
-- Name: encoding_jobs encoding_jobs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_pkey PRIMARY KEY (id);


--
-- Name: entity_user_data entity_user_data_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY entity_user_data
    ADD CONSTRAINT entity_user_data_pkey PRIMARY KEY (user_id, entity_id);


--
-- Name: episode_roster_imports episode_roster_imports_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY episode_roster_imports
    ADD CONSTRAINT episode_roster_imports_pkey PRIMARY KEY (series_id, revision);


--
-- Name: expected_episodes expected_episodes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY expected_episodes
    ADD CONSTRAINT expected_episodes_pkey PRIMARY KEY (id);


--
-- Name: expected_episodes expected_episodes_series_id_source_key_entry_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY expected_episodes
    ADD CONSTRAINT expected_episodes_series_id_source_key_entry_key_key UNIQUE (series_id, source_key, entry_key);


--
-- Name: extra_reserved_paths extra_reserved_paths_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY extra_reserved_paths
    ADD CONSTRAINT extra_reserved_paths_pkey PRIMARY KEY (root_id, relative_path);


--
-- Name: item_background_preview_settings item_background_preview_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_background_preview_settings
    ADD CONSTRAINT item_background_preview_settings_pkey PRIMARY KEY (item_id);


--
-- Name: item_bitmap_subtitles item_bitmap_subtitles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_bitmap_subtitles
    ADD CONSTRAINT item_bitmap_subtitles_pkey PRIMARY KEY (item_id, stream_index);


--
-- Name: item_credits_state item_credits_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_credits_state
    ADD CONSTRAINT item_credits_state_pkey PRIMARY KEY (item_id);


--
-- Name: item_embedded_artwork item_embedded_artwork_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_embedded_artwork
    ADD CONSTRAINT item_embedded_artwork_pkey PRIMARY KEY (item_id);


--
-- Name: item_entities item_entities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_entities
    ADD CONSTRAINT item_entities_pkey PRIMARY KEY (item_id, entity_id, credit_group, "position");


--
-- Name: item_extra_resources item_extra_resources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_extra_resources
    ADD CONSTRAINT item_extra_resources_pkey PRIMARY KEY (resource_item_id);


--
-- Name: item_images item_images_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_images
    ADD CONSTRAINT item_images_pkey PRIMARY KEY (item_id, image_type, image_index);


--
-- Name: item_intro_state item_intro_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_intro_state
    ADD CONSTRAINT item_intro_state_pkey PRIMARY KEY (item_id);


--
-- Name: item_metadata_state item_metadata_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_metadata_state
    ADD CONSTRAINT item_metadata_state_pkey PRIMARY KEY (item_id);


--
-- Name: item_owned_subtitles item_owned_subtitles_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_owned_subtitles
    ADD CONSTRAINT item_owned_subtitles_operation_id_key UNIQUE (operation_id);


--
-- Name: item_owned_subtitles item_owned_subtitles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_owned_subtitles
    ADD CONSTRAINT item_owned_subtitles_pkey PRIMARY KEY (item_id, stream_index);


--
-- Name: item_provider_images item_provider_images_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_provider_images
    ADD CONSTRAINT item_provider_images_pkey PRIMARY KEY (item_id, image_type, image_index);


--
-- Name: item_provider_sources item_provider_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_provider_sources
    ADD CONSTRAINT item_provider_sources_pkey PRIMARY KEY (item_id, provider);


--
-- Name: item_subtitle_provider_sources item_subtitle_provider_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_subtitle_provider_sources
    ADD CONSTRAINT item_subtitle_provider_sources_pkey PRIMARY KEY (item_id, stream_index);


--
-- Name: item_subtitles item_subtitles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_subtitles
    ADD CONSTRAINT item_subtitles_pkey PRIMARY KEY (item_id, stream_index);


--
-- Name: item_theme_resources item_theme_resources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_theme_resources
    ADD CONSTRAINT item_theme_resources_pkey PRIMARY KEY (resource_item_id);


--
-- Name: items items_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY items
    ADD CONSTRAINT items_pkey PRIMARY KEY (id);


--
-- Name: items items_root_id_relative_path_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY items
    ADD CONSTRAINT items_root_id_relative_path_key UNIQUE (root_id, relative_path);


--
-- Name: libraries libraries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY libraries
    ADD CONSTRAINT libraries_pkey PRIMARY KEY (id);


--
-- Name: library_roots library_roots_library_id_path_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY library_roots
    ADD CONSTRAINT library_roots_library_id_path_key UNIQUE (library_id, path);


--
-- Name: library_roots library_roots_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY library_roots
    ADD CONSTRAINT library_roots_pkey PRIMARY KEY (id);


--
-- Name: local_metadata_ingest local_metadata_ingest_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_metadata_ingest
    ADD CONSTRAINT local_metadata_ingest_pkey PRIMARY KEY (item_id);


--
-- Name: local_nfo_recovery_sources local_nfo_recovery_sources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_nfo_recovery_sources
    ADD CONSTRAINT local_nfo_recovery_sources_pkey PRIMARY KEY (item_id);


--
-- Name: local_nfo_recovery_work local_nfo_recovery_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_nfo_recovery_work
    ADD CONSTRAINT local_nfo_recovery_work_pkey PRIMARY KEY (item_id);


--
-- Name: managed_settings managed_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY managed_settings
    ADD CONSTRAINT managed_settings_pkey PRIMARY KEY (id);


--
-- Name: media_collection_entries media_collection_entries_collection_id_position_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_entries
    ADD CONSTRAINT media_collection_entries_collection_id_position_key UNIQUE (collection_id, "position") DEFERRABLE INITIALLY DEFERRED;


--
-- Name: media_collection_entries media_collection_entries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_entries
    ADD CONSTRAINT media_collection_entries_pkey PRIMARY KEY (id);


--
-- Name: media_collection_shares media_collection_shares_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_shares
    ADD CONSTRAINT media_collection_shares_pkey PRIMARY KEY (collection_id, user_id);


--
-- Name: media_collections media_collections_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collections
    ADD CONSTRAINT media_collections_pkey PRIMARY KEY (item_id);


--
-- Name: media_deletion_operations media_deletion_operations_item_id_kind_subtitle_index_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_deletion_operations
    ADD CONSTRAINT media_deletion_operations_item_id_kind_subtitle_index_key UNIQUE (item_id, kind, subtitle_index);


--
-- Name: media_deletion_operations media_deletion_operations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_deletion_operations
    ADD CONSTRAINT media_deletion_operations_pkey PRIMARY KEY (id);


--
-- Name: media_operation_cues media_operation_cues_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operation_cues
    ADD CONSTRAINT media_operation_cues_pkey PRIMARY KEY (operation_id, ordinal);


--
-- Name: media_operations media_operations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operations
    ADD CONSTRAINT media_operations_pkey PRIMARY KEY (id);


--
-- Name: media_operations media_operations_request_actor_id_request_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operations
    ADD CONSTRAINT media_operations_request_actor_id_request_id_key UNIQUE (request_actor_id, request_id);


--
-- Name: notification_deliveries notification_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_deliveries
    ADD CONSTRAINT notification_deliveries_pkey PRIMARY KEY (id);


--
-- Name: notification_deliveries notification_deliveries_registration_id_registration_revisi_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_deliveries
    ADD CONSTRAINT notification_deliveries_registration_id_registration_revisi_key UNIQUE (registration_id, registration_revision, source_sequence, kind);


--
-- Name: notification_journal_state notification_journal_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_journal_state
    ADD CONSTRAINT notification_journal_state_pkey PRIMARY KEY (id);


--
-- Name: notification_registrations notification_registrations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_registrations
    ADD CONSTRAINT notification_registrations_pkey PRIMARY KEY (id);


--
-- Name: notification_registrations notification_registrations_session_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_registrations
    ADD CONSTRAINT notification_registrations_session_id_key UNIQUE (session_id);


--
-- Name: notification_source_events notification_source_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_source_events
    ADD CONSTRAINT notification_source_events_pkey PRIMARY KEY (id);


--
-- Name: notification_source_events notification_source_events_sequence_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_source_events
    ADD CONSTRAINT notification_source_events_sequence_key UNIQUE (sequence);


--
-- Name: notification_transport notification_transport_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_transport
    ADD CONSTRAINT notification_transport_pkey PRIMARY KEY (id);


--
-- Name: play_sessions play_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY play_sessions
    ADD CONSTRAINT play_sessions_pkey PRIMARY KEY (id);


--
-- Name: provider_configuration provider_configuration_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY provider_configuration
    ADD CONSTRAINT provider_configuration_pkey PRIMARY KEY (id);


--
-- Name: runtime_invalidation_epochs runtime_invalidation_epochs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY runtime_invalidation_epochs
    ADD CONSTRAINT runtime_invalidation_epochs_pkey PRIMARY KEY (id);


--
-- Name: scan_jobs scan_jobs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY scan_jobs
    ADD CONSTRAINT scan_jobs_pkey PRIMARY KEY (id);


--
-- Name: scan_pending_targets scan_pending_targets_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY scan_pending_targets
    ADD CONSTRAINT scan_pending_targets_pkey PRIMARY KEY (library_id);


--
-- Name: series_display_order_entries series_display_order_entries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_order_entries
    ADD CONSTRAINT series_display_order_entries_pkey PRIMARY KEY (series_id, season_number, episode_number);


--
-- Name: series_display_order_entries series_display_order_entries_series_id_group_order_episode__key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_order_entries
    ADD CONSTRAINT series_display_order_entries_series_id_group_order_episode__key UNIQUE (series_id, group_order, episode_order);


--
-- Name: series_display_order_entries series_display_order_entries_series_id_ordinal_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_order_entries
    ADD CONSTRAINT series_display_order_entries_series_id_ordinal_key UNIQUE (series_id, ordinal);


--
-- Name: series_display_order_entries series_display_order_entries_series_id_provider_episode_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_order_entries
    ADD CONSTRAINT series_display_order_entries_series_id_provider_episode_id_key UNIQUE (series_id, provider_episode_id);


--
-- Name: series_display_orders series_display_orders_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_orders
    ADD CONSTRAINT series_display_orders_pkey PRIMARY KEY (series_id);


--
-- Name: series_episode_rosters series_episode_rosters_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_episode_rosters
    ADD CONSTRAINT series_episode_rosters_pkey PRIMARY KEY (series_id);


--
-- Name: server_policy_settings server_policy_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY server_policy_settings
    ADD CONSTRAINT server_policy_settings_pkey PRIMARY KEY (id);


--
-- Name: server_settings server_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY server_settings
    ADD CONSTRAINT server_settings_pkey PRIMARY KEY (key);


--
-- Name: sessions sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);


--
-- Name: sessions sessions_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_token_hash_key UNIQUE (token_hash);


--
-- Name: subtitle_timeline_queue subtitle_timeline_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY subtitle_timeline_queue
    ADD CONSTRAINT subtitle_timeline_queue_pkey PRIMARY KEY (item_id);


--
-- Name: subtitle_timeline_requests subtitle_timeline_requests_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY subtitle_timeline_requests
    ADD CONSTRAINT subtitle_timeline_requests_pkey PRIMARY KEY (request_id);


--
-- Name: task_run_children task_children_library_scope_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_children
    ADD CONSTRAINT task_children_library_scope_key UNIQUE (run_id, library_id, analysis_scope_key);


--
-- Name: task_definitions task_definitions_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_definitions
    ADD CONSTRAINT task_definitions_key_key UNIQUE (key);


--
-- Name: task_definitions task_definitions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_definitions
    ADD CONSTRAINT task_definitions_pkey PRIMARY KEY (id);


--
-- Name: task_event_library_scopes task_event_library_scopes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_event_library_scopes
    ADD CONSTRAINT task_event_library_scopes_pkey PRIMARY KEY (event_name, library_id);


--
-- Name: task_event_scope_cursors task_event_scope_cursors_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_event_scope_cursors
    ADD CONSTRAINT task_event_scope_cursors_pkey PRIMARY KEY (event_name);


--
-- Name: task_occurrences task_occurrences_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_occurrences
    ADD CONSTRAINT task_occurrences_pkey PRIMARY KEY (id);


--
-- Name: task_occurrences task_occurrences_trigger_id_schedule_revision_due_at_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_occurrences
    ADD CONSTRAINT task_occurrences_trigger_id_schedule_revision_due_at_key UNIQUE (trigger_id, schedule_revision, due_at);


--
-- Name: task_run_children task_run_children_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_children
    ADD CONSTRAINT task_run_children_pkey PRIMARY KEY (id);


--
-- Name: task_run_children task_run_children_run_id_ordinal_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_children
    ADD CONSTRAINT task_run_children_run_id_ordinal_key UNIQUE (run_id, ordinal);


--
-- Name: task_run_requests task_run_requests_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_requests
    ADD CONSTRAINT task_run_requests_pkey PRIMARY KEY (task_id, request_id);


--
-- Name: task_runs task_runs_id_task_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_runs
    ADD CONSTRAINT task_runs_id_task_id_key UNIQUE (id, task_id);


--
-- Name: task_runs task_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_runs
    ADD CONSTRAINT task_runs_pkey PRIMARY KEY (id);


--
-- Name: task_system_event_receipts task_system_event_receipts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_system_event_receipts
    ADD CONSTRAINT task_system_event_receipts_pkey PRIMARY KEY (trigger_id, schedule_revision, last_sequence);


--
-- Name: task_system_events task_system_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_system_events
    ADD CONSTRAINT task_system_events_pkey PRIMARY KEY (name);


--
-- Name: task_triggers task_triggers_identity_revision_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_triggers
    ADD CONSTRAINT task_triggers_identity_revision_key UNIQUE (id, task_id, schedule_revision);


--
-- Name: task_triggers task_triggers_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_triggers
    ADD CONSTRAINT task_triggers_pkey PRIMARY KEY (id);


--
-- Name: theme_owner_ids theme_owner_ids_item_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY theme_owner_ids
    ADD CONSTRAINT theme_owner_ids_item_id_key UNIQUE (item_id);


--
-- Name: theme_owner_ids theme_owner_ids_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY theme_owner_ids
    ADD CONSTRAINT theme_owner_ids_pkey PRIMARY KEY (id);


--
-- Name: theme_reserved_paths theme_reserved_paths_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY theme_reserved_paths
    ADD CONSTRAINT theme_reserved_paths_pkey PRIMARY KEY (root_id, relative_path);


--
-- Name: user_activity user_activity_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_activity
    ADD CONSTRAINT user_activity_pkey PRIMARY KEY (user_id);


--
-- Name: user_item_data user_item_data_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_item_data
    ADD CONSTRAINT user_item_data_pkey PRIMARY KEY (user_id, item_id);


--
-- Name: user_settings user_settings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_settings
    ADD CONSTRAINT user_settings_pkey PRIMARY KEY (user_id);


--
-- Name: users users_normalized_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY users
    ADD CONSTRAINT users_normalized_name_key UNIQUE (normalized_name);


--
-- Name: users users_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);


--
-- Name: video_seek_ingest video_seek_ingest_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY video_seek_ingest
    ADD CONSTRAINT video_seek_ingest_pkey PRIMARY KEY (item_id);


--
-- Name: activity_entries_action_date_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activity_entries_action_date_idx ON activity_entries USING btree (action, created_at DESC, id DESC);


--
-- Name: activity_entries_actor_date_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activity_entries_actor_date_idx ON activity_entries USING btree (actor_id, created_at DESC, id DESC) WHERE (actor_id <> ''::text);


--
-- Name: activity_entries_backup_published_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX activity_entries_backup_published_idx ON activity_entries USING btree (resource_id) WHERE (action = 'backup.published'::text);


--
-- Name: activity_entries_backup_restore_phase_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX activity_entries_backup_restore_phase_idx ON activity_entries USING btree (action, resource_id) WHERE (action = ANY (ARRAY['backup.requested'::text, 'backup.cancel_requested'::text, 'backup.finished'::text, 'backup.imported'::text, 'backup.delete_requested'::text, 'backup.deleted'::text, 'restore.requested'::text, 'restore.planned'::text, 'restore.apply_requested'::text, 'restore.applied'::text, 'restore.rollback_requested'::text, 'restore.cancel_requested'::text, 'restore.failed'::text]));


--
-- Name: activity_entries_date_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activity_entries_date_idx ON activity_entries USING btree (created_at DESC, id DESC);


--
-- Name: activity_entries_playback_observation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX activity_entries_playback_observation_idx ON activity_entries USING btree (action, observation_fingerprint) WHERE (action = ANY (ARRAY['playback.started'::text, 'playback.stopped'::text]));


--
-- Name: activity_entries_severity_date_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activity_entries_severity_date_idx ON activity_entries USING btree (severity, created_at DESC, id DESC);


--
-- Name: admin_notification_delivery_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX admin_notification_delivery_due_idx ON admin_notification_deliveries USING btree (due_at, id) WHERE (state = 'pending'::text);


--
-- Name: admin_notification_delivery_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX admin_notification_delivery_target_idx ON admin_notification_deliveries USING btree (destination_id, created_at, id);


--
-- Name: analysis_feature_cache_lru; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX analysis_feature_cache_lru ON analysis_feature_cache USING btree (last_used_at, cache_key);


--
-- Name: analysis_intro_audit_item; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX analysis_intro_audit_item ON analysis_intro_audit USING btree (item_id, id DESC);


--
-- Name: application_key_clients_presence_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX application_key_clients_presence_idx ON application_key_clients USING btree (last_seen_at DESC, id);


--
-- Name: application_key_devices_current_reported_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX application_key_devices_current_reported_id_idx ON application_key_devices USING btree (reported_device_id) WHERE (deleted_at IS NULL);


--
-- Name: application_keys_device_generation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX application_keys_device_generation_idx ON application_keys USING btree (reported_device_numeric_id, credential_id);


--
-- Name: audio_timing_ingest_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audio_timing_ingest_pending_idx ON audio_timing_ingest USING btree (scan_job_id, item_id) WHERE (completed_at IS NULL);


--
-- Name: audio_waveform_queue_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audio_waveform_queue_pending_idx ON audio_waveform_queue USING btree (requested_at, item_id) WHERE (requested_revision > completed_revision);


--
-- Name: background_preview_queue_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX background_preview_queue_pending_idx ON background_preview_queue USING btree (requested_at, item_id) WHERE (requested_revision > completed_revision);


--
-- Name: backup_policy_completed_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX backup_policy_completed_idx ON backup_policy_runs USING btree (deployment_id, created_at DESC, run_id DESC) WHERE (state = 'completed'::text);


--
-- Name: catalog_entities_name_grams_gin_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX catalog_entities_name_grams_gin_idx ON catalog_entities USING gin (goby_search_grams(name));


--
-- Name: client_playback_references_application_client_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX client_playback_references_application_client_idx ON client_playback_references USING btree (application_client_id);


--
-- Name: client_playback_references_auth_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX client_playback_references_auth_idx ON client_playback_references USING btree (auth_session_id);


--
-- Name: devices_current_activity_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX devices_current_activity_idx ON devices USING btree (last_seen_at DESC, id DESC) WHERE (deleted_at IS NULL);


--
-- Name: devices_current_reported_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX devices_current_reported_id_idx ON devices USING btree (reported_device_id) WHERE (deleted_at IS NULL);


--
-- Name: dolby_vision_verifications_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX dolby_vision_verifications_due_idx ON dolby_vision_verifications USING btree (retry_at, item_id, stream_index) WHERE (evidence IS NULL);


--
-- Name: dolby_vision_verifications_scan_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX dolby_vision_verifications_scan_idx ON dolby_vision_verifications USING btree (scan_job_id, item_id, stream_index);


--
-- Name: encoding_jobs_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_active_idx ON encoding_jobs USING btree (state, updated_at, id) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text]));


--
-- Name: encoding_jobs_application_client_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_application_client_idx ON encoding_jobs USING btree (application_client_id);


--
-- Name: encoding_jobs_auth_session_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_auth_session_idx ON encoding_jobs USING btree (auth_session_id, id);


--
-- Name: encoding_jobs_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_item_idx ON encoding_jobs USING btree (item_id, id);


--
-- Name: encoding_jobs_play_session_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_play_session_idx ON encoding_jobs USING btree (play_session_id, id);


--
-- Name: encoding_jobs_user_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX encoding_jobs_user_recent_idx ON encoding_jobs USING btree (user_id, created_at DESC, id);


--
-- Name: entity_user_data_entity_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX entity_user_data_entity_idx ON entity_user_data USING btree (entity_id);


--
-- Name: episode_roster_imports_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX episode_roster_imports_source_idx ON episode_roster_imports USING btree (series_id, source_key, source_revision);


--
-- Name: expected_episodes_active_number_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX expected_episodes_active_number_idx ON expected_episodes USING btree (series_id, season_number, episode_number) WHERE active;


--
-- Name: expected_episodes_active_series_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX expected_episodes_active_series_idx ON expected_episodes USING btree (series_id, id) WHERE active;


--
-- Name: expected_episodes_import_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX expected_episodes_import_idx ON expected_episodes USING btree (series_id, import_revision, id);


--
-- Name: item_bitmap_subtitles_active_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX item_bitmap_subtitles_active_source_idx ON item_bitmap_subtitles USING btree (item_id, relative_path, source_stream_index) WHERE active;


--
-- Name: item_bitmap_subtitles_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_bitmap_subtitles_root_idx ON item_bitmap_subtitles USING btree (root_id);


--
-- Name: item_entities_entity_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_entities_entity_item_idx ON item_entities USING btree (entity_id, item_id);


--
-- Name: item_extra_resources_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_extra_resources_owner_idx ON item_extra_resources USING btree (owner_item_id, kind, resource_item_id);


--
-- Name: item_images_primary_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_images_primary_root_idx ON item_images USING btree (root_id) WHERE ((image_type = 'Primary'::text) AND (image_index = 0));


--
-- Name: item_images_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_images_root_idx ON item_images USING btree (root_id);


--
-- Name: item_owned_subtitles_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_owned_subtitles_root_idx ON item_owned_subtitles USING btree (root_id);


--
-- Name: item_provider_images_fetched_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_provider_images_fetched_idx ON item_provider_images USING btree (fetched_at);


--
-- Name: item_subtitles_active_path_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX item_subtitles_active_path_idx ON item_subtitles USING btree (item_id, relative_path) WHERE active;


--
-- Name: item_subtitles_detached_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_subtitles_detached_active_idx ON item_subtitles USING btree (item_id) WHERE (active AND detached);


--
-- Name: item_subtitles_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_subtitles_root_idx ON item_subtitles USING btree (root_id);


--
-- Name: item_theme_resources_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX item_theme_resources_owner_idx ON item_theme_resources USING btree (owner_item_id, kind, resource_item_id);


--
-- Name: items_file_identity_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_file_identity_idx ON items USING btree (library_id, file_identity) WHERE (file_identity <> ''::text);


--
-- Name: items_library_parent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_library_parent_idx ON items USING btree (library_id, parent_id);


--
-- Name: items_library_sort_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_library_sort_idx ON items USING btree (library_id, lower(sort_name) COLLATE "C", id COLLATE "C") WHERE (type <> 'CollectionFolder'::text);


--
-- Name: items_library_type_created_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_library_type_created_idx ON items USING btree (library_id, type, created_at DESC, id);


--
-- Name: items_name_grams_gin_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_name_grams_gin_idx ON items USING gin (goby_search_grams(name)) WHERE (type <> 'CollectionFolder'::text);


--
-- Name: items_parent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_parent_idx ON items USING btree (parent_id);


--
-- Name: items_type_created_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_type_created_idx ON items USING btree (type, created_at DESC, id);


--
-- Name: items_type_sort_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX items_type_sort_idx ON items USING btree (type, lower(sort_name) COLLATE "C", id COLLATE "C");


--
-- Name: local_metadata_ingest_scan_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX local_metadata_ingest_scan_idx ON local_metadata_ingest USING btree (scan_job_id, item_id);


--
-- Name: local_nfo_recovery_sources_scan_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX local_nfo_recovery_sources_scan_idx ON local_nfo_recovery_sources USING btree (scan_job_id, item_id);


--
-- Name: local_nfo_recovery_work_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX local_nfo_recovery_work_due_idx ON local_nfo_recovery_work USING btree (retry_at, item_id) WHERE (status = ANY (ARRAY['pending'::text, 'verify_outcome'::text]));


--
-- Name: media_collection_entries_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_collection_entries_item_idx ON media_collection_entries USING btree (item_id, collection_id);


--
-- Name: media_collection_shares_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_collection_shares_user_idx ON media_collection_shares USING btree (user_id, collection_id);


--
-- Name: media_collections_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_collections_owner_idx ON media_collections USING btree (owner_id, item_id);


--
-- Name: media_deletion_operations_library_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_deletion_operations_library_idx ON media_deletion_operations USING btree (library_id);


--
-- Name: media_operations_history_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_history_idx ON media_operations USING btree (created_at DESC, id DESC);


--
-- Name: media_operations_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_item_idx ON media_operations USING btree (item_id) WHERE (item_id IS NOT NULL);


--
-- Name: media_operations_one_active_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX media_operations_one_active_source_idx ON media_operations USING btree (source_item_id) WHERE ((state = ANY (ARRAY['queued'::text, 'running'::text, 'applying'::text])) OR (publication_phase = ANY (ARRAY['prepared'::text, 'catalog_committed'::text])));


--
-- Name: media_operations_pending_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_pending_order_idx ON media_operations USING btree (((cancel_requested_at IS NOT NULL)) DESC, created_at, id) WHERE ((worker_token = ''::text) AND ((state = ANY (ARRAY['queued'::text, 'applying'::text])) OR ((state = ANY (ARRAY['ready'::text, 'interrupted'::text])) AND (cancel_requested_at IS NOT NULL))));


--
-- Name: media_operations_publication_library_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_publication_library_idx ON media_operations USING btree (source_library_id) WHERE (publication_phase = ANY (ARRAY['prepared'::text, 'catalog_committed'::text]));


--
-- Name: media_operations_publication_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_publication_root_idx ON media_operations USING btree (source_root_id) WHERE (publication_phase = ANY (ARRAY['prepared'::text, 'catalog_committed'::text]));


--
-- Name: media_operations_runnable_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_runnable_idx ON media_operations USING btree (created_at, id) WHERE (state = 'queued'::text);


--
-- Name: media_operations_source_history_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX media_operations_source_history_idx ON media_operations USING btree (source_item_id, created_at DESC, id DESC);


--
-- Name: notification_delivery_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX notification_delivery_due_idx ON notification_deliveries USING btree (due_at, id) WHERE (state = 'pending'::text);


--
-- Name: notification_delivery_registration_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX notification_delivery_registration_idx ON notification_deliveries USING btree (registration_id, created_at, id);


--
-- Name: notification_registration_enabled_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX notification_registration_enabled_user_idx ON notification_registrations USING btree (user_id) WHERE enabled;


--
-- Name: play_sessions_application_client_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX play_sessions_application_client_idx ON play_sessions USING btree (application_client_id);


--
-- Name: play_sessions_current_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX play_sessions_current_source_idx ON play_sessions USING btree (user_id, auth_session_id, application_client_id, device_id, item_id, media_source_id) NULLS NOT DISTINCT WHERE ((NOT client_correlated) AND (state = ANY (ARRAY['Prepared'::text, 'Playing'::text, 'Paused'::text])));


--
-- Name: play_sessions_expiry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX play_sessions_expiry_idx ON play_sessions USING btree (expires_at, id);


--
-- Name: play_sessions_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX play_sessions_item_idx ON play_sessions USING btree (item_id);


--
-- Name: play_sessions_owner_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX play_sessions_owner_recent_idx ON play_sessions USING btree (auth_session_id, created_at DESC, id);


--
-- Name: play_sessions_user_expiry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX play_sessions_user_expiry_idx ON play_sessions USING btree (user_id, expires_at, id);


--
-- Name: scan_jobs_created_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_jobs_created_idx ON scan_jobs USING btree (created_at DESC, id);


--
-- Name: scan_jobs_one_active_library_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX scan_jobs_one_active_library_idx ON scan_jobs USING btree (library_id) WHERE (status = ANY (ARRAY['Queued'::text, 'Running'::text]));


--
-- Name: scan_jobs_task_child_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX scan_jobs_task_child_id_idx ON scan_jobs USING btree (task_child_id) WHERE (task_child_id IS NOT NULL);


--
-- Name: sessions_active_expiry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_active_expiry_idx ON sessions USING btree (expires_at) WHERE (revoked_at IS NULL);


--
-- Name: sessions_application_key_presence_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_application_key_presence_idx ON sessions USING btree (last_seen_at DESC, id) WHERE ((kind = 'application_key'::text) AND (revoked_at IS NULL));


--
-- Name: sessions_device_registry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_device_registry_idx ON sessions USING btree (device_registry_id, id) WHERE ((device_registry_id IS NOT NULL) AND (kind = 'emby'::text));


--
-- Name: sessions_emby_presence_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_emby_presence_idx ON sessions USING btree (last_seen_at DESC, id) WHERE ((kind = 'emby'::text) AND (revoked_at IS NULL));


--
-- Name: sessions_emby_user_presence_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_emby_user_presence_idx ON sessions USING btree (user_id, last_seen_at DESC, id) WHERE ((kind = 'emby'::text) AND (revoked_at IS NULL));


--
-- Name: sessions_user_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions_user_id_idx ON sessions USING btree (user_id);


--
-- Name: subtitle_timeline_queue_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX subtitle_timeline_queue_pending_idx ON subtitle_timeline_queue USING btree (requested_at, item_id) WHERE (requested_revision > completed_revision);


--
-- Name: task_event_library_scopes_event_seq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_event_library_scopes_event_seq_idx ON task_event_library_scopes USING btree (event_name, event_sequence, library_id);


--
-- Name: task_run_children_active_exec_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_run_children_active_exec_idx ON task_run_children USING btree (run_id) WHERE ((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (executor_token IS NOT NULL));


--
-- Name: task_run_children_dispatch_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_run_children_dispatch_idx ON task_run_children USING btree (run_id, ordinal, id) WHERE (state = ANY (ARRAY['waiting'::text, 'queued'::text, 'running'::text]));


--
-- Name: task_run_children_library_run_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_run_children_library_run_idx ON task_run_children USING btree (library_id, run_id) WHERE (library_id <> ''::text);


--
-- Name: task_run_children_scan_job_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX task_run_children_scan_job_idx ON task_run_children USING btree (scan_job_id) WHERE (scan_job_id IS NOT NULL);


--
-- Name: task_run_requests_run_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_run_requests_run_idx ON task_run_requests USING btree (run_id);


--
-- Name: task_runs_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_runs_active_idx ON task_runs USING btree (created_at, id) WHERE (state = ANY (ARRAY['pending'::text, 'running'::text, 'stopping'::text]));


--
-- Name: task_runs_completed_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_runs_completed_idx ON task_runs USING btree (task_id, finished_at DESC, id DESC) WHERE (finished_at IS NOT NULL);


--
-- Name: task_runs_history_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_runs_history_idx ON task_runs USING btree (task_id, created_at DESC, id DESC);


--
-- Name: task_runs_one_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX task_runs_one_active_idx ON task_runs USING btree (task_id) WHERE (state = ANY (ARRAY['pending'::text, 'running'::text, 'stopping'::text]));


--
-- Name: task_runs_request_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX task_runs_request_id_idx ON task_runs USING btree (task_id, request_id) WHERE (request_id IS NOT NULL);


--
-- Name: task_triggers_active_position_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX task_triggers_active_position_idx ON task_triggers USING btree (task_id, "position") WHERE (retired_at IS NULL);


--
-- Name: task_triggers_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX task_triggers_due_idx ON task_triggers USING btree (next_fire_at, id) WHERE ((retired_at IS NULL) AND (next_fire_at IS NOT NULL));


--
-- Name: theme_owner_ids_virtual_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX theme_owner_ids_virtual_root_idx ON theme_owner_ids USING btree (virtual_root) WHERE virtual_root;


--
-- Name: user_item_data_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_item_data_item_idx ON user_item_data USING btree (item_id);


--
-- Name: user_item_data_resume_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_item_data_resume_idx ON user_item_data USING btree (user_id, last_played_at DESC, item_id) WHERE ((playback_position_ticks > 0) AND (NOT played));


--
-- Name: video_seek_ingest_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX video_seek_ingest_due_idx ON video_seek_ingest USING btree (retry_at, item_id) WHERE (indexes IS NULL);


--
-- Name: video_seek_ingest_scan_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX video_seek_ingest_scan_idx ON video_seek_ingest USING btree (scan_job_id, item_id);


--
-- Name: activity_entries admin_activity_notification; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER admin_activity_notification AFTER INSERT ON activity_entries FOR EACH ROW EXECUTE FUNCTION goby_queue_admin_activity_notification();


--
-- Name: analysis_run_profiles analysis_profile_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER analysis_profile_immutable BEFORE UPDATE ON analysis_run_profiles FOR EACH ROW EXECUTE FUNCTION prevent_analysis_snapshot_update();


--
-- Name: analysis_work_sources analysis_sources_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER analysis_sources_immutable BEFORE UPDATE ON analysis_work_sources FOR EACH ROW EXECUTE FUNCTION prevent_analysis_snapshot_update();


--
-- Name: analysis_work analysis_work_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER analysis_work_immutable BEFORE UPDATE ON analysis_work FOR EACH ROW EXECUTE FUNCTION prevent_analysis_snapshot_update();


--
-- Name: artwork_images artwork_images_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artwork_images_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON artwork_images FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: artwork_state artwork_state_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artwork_state_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON artwork_state FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: catalog_entities catalog_entities_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_entities_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON catalog_entities FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: catalog_entities catalog_entities_name_hash; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_entities_name_hash BEFORE INSERT OR UPDATE OF name ON catalog_entities FOR EACH ROW EXECUTE FUNCTION set_catalog_entity_name_hash();


--
-- Name: client_playback_references client_playback_references_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER client_playback_references_bump_auth_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON client_playback_references FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: devices devices_change_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER devices_change_bump_auth_epoch AFTER INSERT OR DELETE OR TRUNCATE ON devices FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: devices devices_update_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER devices_update_bump_auth_epoch AFTER UPDATE OF custom_name, deleted_at ON devices FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: extra_reserved_paths extra_reserved_paths_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER extra_reserved_paths_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON extra_reserved_paths FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_embedded_artwork item_embedded_artwork_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_embedded_artwork_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_embedded_artwork FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_entities item_entities_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_entities_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_entities FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_extra_resources item_extra_resources_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_extra_resources_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_extra_resources FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_images item_images_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_images_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_images FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_provider_images item_provider_images_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_provider_images_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_provider_images FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: item_theme_resources item_theme_resources_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER item_theme_resources_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON item_theme_resources FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: items items_assign_theme_owner_id; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER items_assign_theme_owner_id AFTER INSERT ON items REFERENCING NEW TABLE AS new_items FOR EACH STATEMENT EXECUTE FUNCTION assign_theme_owner_id();


--
-- Name: items items_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER items_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON items FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: items items_initialize_metadata_state; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER items_initialize_metadata_state AFTER INSERT ON items REFERENCING NEW TABLE AS new_items FOR EACH STATEMENT EXECUTE FUNCTION initialize_catalog_metadata_state();


--
-- Name: items items_media_operation_source_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER items_media_operation_source_revision BEFORE INSERT OR UPDATE OF root_id, relative_path, file_identity, file_size, modified_at, media ON items FOR EACH ROW EXECUTE FUNCTION refresh_item_media_operation_source_revision();


--
-- Name: items items_pending_media_publication; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER items_pending_media_publication BEFORE DELETE ON items FOR EACH ROW EXECUTE FUNCTION prevent_owner_changes_during_media_publication();


--
-- Name: libraries libraries_pending_media_publication; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER libraries_pending_media_publication BEFORE DELETE ON libraries FOR EACH ROW EXECUTE FUNCTION prevent_owner_changes_during_media_publication();


--
-- Name: library_roots library_roots_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_roots_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON library_roots FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: library_roots library_roots_edit_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_roots_edit_revision AFTER INSERT OR DELETE OR UPDATE OF library_id, path, allowed_path, relative_path, binding_revision, storage_binding ON library_roots FOR EACH ROW EXECUTE FUNCTION advance_library_edit_revision();


--
-- Name: library_roots library_roots_pending_media_deletion; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_roots_pending_media_deletion BEFORE UPDATE OF path, allowed_path, relative_path, binding_revision, storage_binding ON library_roots FOR EACH ROW EXECUTE FUNCTION prevent_root_changes_during_media_deletion();


--
-- Name: library_roots library_roots_pending_media_publication; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_roots_pending_media_publication BEFORE DELETE OR UPDATE OF path, allowed_path, relative_path, binding_revision, storage_binding ON library_roots FOR EACH ROW EXECUTE FUNCTION prevent_owner_changes_during_media_publication();


--
-- Name: media_deletion_operations media_deletion_operations_pending_media_publication; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_deletion_operations_pending_media_publication BEFORE INSERT ON media_deletion_operations FOR EACH ROW EXECUTE FUNCTION prevent_deletions_during_media_publication();


--
-- Name: media_operations media_operations_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_operations_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON media_operations FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: media_operations media_operations_immutable_request; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_operations_immutable_request BEFORE UPDATE ON media_operations FOR EACH ROW EXECUTE FUNCTION preserve_media_operation_request();


--
-- Name: media_operations media_operations_publication_admission; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_operations_publication_admission BEFORE INSERT OR UPDATE OF publication_phase, item_id, library_id, root_id ON media_operations FOR EACH ROW EXECUTE FUNCTION guard_media_operation_publication();


--
-- Name: play_sessions play_sessions_delete_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER play_sessions_delete_bump_auth_epoch AFTER DELETE OR TRUNCATE ON play_sessions FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: play_sessions play_sessions_expiry_shrink_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER play_sessions_expiry_shrink_bump_auth_epoch AFTER UPDATE OF expires_at ON play_sessions FOR EACH ROW EXECUTE FUNCTION goby_bump_auth_epoch_on_play_expiry_shrink();


--
-- Name: play_sessions play_sessions_update_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER play_sessions_update_bump_auth_epoch AFTER UPDATE OF state, item_id, media_source_id, user_id, auth_session_id, device_id, application_client_id, is_dynamic ON play_sessions FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: scan_jobs scan_jobs_pending_media_deletion; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER scan_jobs_pending_media_deletion BEFORE INSERT OR UPDATE OF status ON scan_jobs FOR EACH ROW EXECUTE FUNCTION prevent_scans_during_media_deletion();


--
-- Name: scan_jobs scan_jobs_pending_media_publication; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER scan_jobs_pending_media_publication BEFORE INSERT OR UPDATE OF status, library_id ON scan_jobs FOR EACH ROW EXECUTE FUNCTION prevent_scans_during_media_publication();


--
-- Name: sessions sessions_change_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER sessions_change_bump_auth_epoch AFTER INSERT OR DELETE OR TRUNCATE ON sessions FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: sessions sessions_update_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER sessions_update_bump_auth_epoch AFTER UPDATE OF revoked_at, expires_at, user_id, device_id, device_name, device_registry_id, kind, local_auth, token_hash ON sessions FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: task_run_children task_children_analysis_scope_key; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER task_children_analysis_scope_key BEFORE INSERT OR UPDATE OF run_id, analysis_scope_key ON task_run_children FOR EACH ROW EXECUTE FUNCTION enforce_task_analysis_scope_key();


--
-- Name: theme_reserved_paths theme_reserved_paths_bump_catalog_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER theme_reserved_paths_bump_catalog_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON theme_reserved_paths FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();


--
-- Name: users users_bump_auth_epoch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER users_bump_auth_epoch AFTER INSERT OR DELETE OR UPDATE OR TRUNCATE ON users FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();


--
-- Name: users users_delete_owned_media_collections; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER users_delete_owned_media_collections BEFORE DELETE ON users FOR EACH ROW EXECUTE FUNCTION delete_owned_media_collection_items();


--
-- Name: admin_notification_deliveries admin_notification_deliveries_destination_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY admin_notification_deliveries
    ADD CONSTRAINT admin_notification_deliveries_destination_id_fkey FOREIGN KEY (destination_id) REFERENCES admin_notification_destinations(id) ON DELETE CASCADE;


--
-- Name: admin_notification_destinations admin_notification_destinations_owner_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY admin_notification_destinations
    ADD CONSTRAINT admin_notification_destinations_owner_user_id_fkey FOREIGN KEY (owner_user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: analysis_credits_detection_sources analysis_credits_detection_sources_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_credits_detection_sources
    ADD CONSTRAINT analysis_credits_detection_sources_item_id_fkey FOREIGN KEY (item_id) REFERENCES analysis_credits_detections(item_id) ON DELETE CASCADE;


--
-- Name: analysis_credits_detections analysis_credits_detections_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_credits_detections
    ADD CONSTRAINT analysis_credits_detections_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_detection_sources analysis_detection_sources_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_detection_sources
    ADD CONSTRAINT analysis_detection_sources_item_id_fkey FOREIGN KEY (item_id) REFERENCES analysis_detections(item_id) ON DELETE CASCADE;


--
-- Name: analysis_detections analysis_detections_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_detections
    ADD CONSTRAINT analysis_detections_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_feature_cache analysis_feature_cache_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_feature_cache
    ADD CONSTRAINT analysis_feature_cache_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_intro_decisions analysis_intro_decisions_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_intro_decisions
    ADD CONSTRAINT analysis_intro_decisions_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_intro_decisions analysis_intro_decisions_updated_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_intro_decisions
    ADD CONSTRAINT analysis_intro_decisions_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: analysis_preview_state analysis_preview_state_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_preview_state
    ADD CONSTRAINT analysis_preview_state_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_previews analysis_previews_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_previews
    ADD CONSTRAINT analysis_previews_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: analysis_run_profiles analysis_run_profiles_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_run_profiles
    ADD CONSTRAINT analysis_run_profiles_run_id_fkey FOREIGN KEY (run_id) REFERENCES task_runs(id) ON DELETE CASCADE;


--
-- Name: analysis_work analysis_work_child_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work
    ADD CONSTRAINT analysis_work_child_id_fkey FOREIGN KEY (child_id) REFERENCES task_run_children(id) ON DELETE CASCADE;


--
-- Name: analysis_work analysis_work_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work
    ADD CONSTRAINT analysis_work_run_id_fkey FOREIGN KEY (run_id) REFERENCES analysis_run_profiles(run_id) ON DELETE CASCADE;


--
-- Name: analysis_work_sources analysis_work_sources_child_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY analysis_work_sources
    ADD CONSTRAINT analysis_work_sources_child_id_fkey FOREIGN KEY (child_id) REFERENCES analysis_work(child_id) ON DELETE CASCADE;


--
-- Name: application_key_clients application_key_clients_credential_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_key_clients
    ADD CONSTRAINT application_key_clients_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: application_keys application_keys_created_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_keys
    ADD CONSTRAINT application_keys_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: application_keys application_keys_credential_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_keys
    ADD CONSTRAINT application_keys_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: application_keys application_keys_device_generation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY application_keys
    ADD CONSTRAINT application_keys_device_generation_fkey FOREIGN KEY (reported_device_numeric_id) REFERENCES application_key_devices(id);


--
-- Name: artwork_images artwork_images_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_images
    ADD CONSTRAINT artwork_images_state_id_fkey FOREIGN KEY (state_id) REFERENCES artwork_state(id) ON DELETE CASCADE;


--
-- Name: artwork_state artwork_state_entity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_entity_id_fkey FOREIGN KEY (entity_id) REFERENCES catalog_entities(id) ON DELETE CASCADE;


--
-- Name: artwork_state artwork_state_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: artwork_state artwork_state_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY artwork_state
    ADD CONSTRAINT artwork_state_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: audio_timing_ingest audio_timing_ingest_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_timing_ingest
    ADD CONSTRAINT audio_timing_ingest_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: audio_timing_ingest audio_timing_ingest_scan_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_timing_ingest
    ADD CONSTRAINT audio_timing_ingest_scan_job_id_fkey FOREIGN KEY (scan_job_id) REFERENCES scan_jobs(id) ON DELETE CASCADE;


--
-- Name: audio_waveform_queue audio_waveform_queue_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY audio_waveform_queue
    ADD CONSTRAINT audio_waveform_queue_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: background_preview_queue background_preview_queue_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY background_preview_queue
    ADD CONSTRAINT background_preview_queue_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: client_playback_references client_playback_references_application_client_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_application_client_id_fkey FOREIGN KEY (application_client_id) REFERENCES application_key_clients(id) ON DELETE CASCADE;


--
-- Name: client_playback_references client_playback_references_auth_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_auth_session_id_fkey FOREIGN KEY (auth_session_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: client_playback_references client_playback_references_play_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_play_session_id_fkey FOREIGN KEY (play_session_id) REFERENCES play_sessions(id) ON DELETE SET NULL;


--
-- Name: client_playback_references client_playback_references_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY client_playback_references
    ADD CONSTRAINT client_playback_references_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: devices devices_last_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_last_user_id_fkey FOREIGN KEY (last_user_id) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: display_preferences display_preferences_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY display_preferences
    ADD CONSTRAINT display_preferences_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: dolby_vision_verifications dolby_vision_verifications_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY dolby_vision_verifications
    ADD CONSTRAINT dolby_vision_verifications_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: dolby_vision_verifications dolby_vision_verifications_scan_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY dolby_vision_verifications
    ADD CONSTRAINT dolby_vision_verifications_scan_job_id_fkey FOREIGN KEY (scan_job_id) REFERENCES scan_jobs(id) ON DELETE CASCADE;


--
-- Name: encoding_jobs encoding_jobs_application_client_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_application_client_id_fkey FOREIGN KEY (application_client_id) REFERENCES application_key_clients(id) ON DELETE CASCADE;


--
-- Name: encoding_jobs encoding_jobs_auth_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_auth_session_id_fkey FOREIGN KEY (auth_session_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: encoding_jobs encoding_jobs_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: encoding_jobs encoding_jobs_play_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_play_session_id_fkey FOREIGN KEY (play_session_id) REFERENCES play_sessions(id) ON DELETE CASCADE;


--
-- Name: encoding_jobs encoding_jobs_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY encoding_jobs
    ADD CONSTRAINT encoding_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: entity_user_data entity_user_data_entity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY entity_user_data
    ADD CONSTRAINT entity_user_data_entity_id_fkey FOREIGN KEY (entity_id) REFERENCES catalog_entities(id) ON DELETE CASCADE;


--
-- Name: entity_user_data entity_user_data_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY entity_user_data
    ADD CONSTRAINT entity_user_data_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: episode_roster_imports episode_roster_imports_series_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY episode_roster_imports
    ADD CONSTRAINT episode_roster_imports_series_id_fkey FOREIGN KEY (series_id) REFERENCES series_episode_rosters(series_id) ON DELETE CASCADE;


--
-- Name: expected_episodes expected_episodes_series_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY expected_episodes
    ADD CONSTRAINT expected_episodes_series_id_fkey FOREIGN KEY (series_id) REFERENCES series_episode_rosters(series_id) ON DELETE CASCADE;


--
-- Name: expected_episodes expected_episodes_series_id_import_revision_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY expected_episodes
    ADD CONSTRAINT expected_episodes_series_id_import_revision_fkey FOREIGN KEY (series_id, import_revision) REFERENCES episode_roster_imports(series_id, revision);


--
-- Name: extra_reserved_paths extra_reserved_paths_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY extra_reserved_paths
    ADD CONSTRAINT extra_reserved_paths_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: item_background_preview_settings item_background_preview_settings_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_background_preview_settings
    ADD CONSTRAINT item_background_preview_settings_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_background_preview_settings item_background_preview_settings_updated_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_background_preview_settings
    ADD CONSTRAINT item_background_preview_settings_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: item_bitmap_subtitles item_bitmap_subtitles_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_bitmap_subtitles
    ADD CONSTRAINT item_bitmap_subtitles_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_bitmap_subtitles item_bitmap_subtitles_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_bitmap_subtitles
    ADD CONSTRAINT item_bitmap_subtitles_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: item_credits_state item_credits_state_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_credits_state
    ADD CONSTRAINT item_credits_state_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_credits_state item_credits_state_last_edited_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_credits_state
    ADD CONSTRAINT item_credits_state_last_edited_by_fkey FOREIGN KEY (last_edited_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: item_embedded_artwork item_embedded_artwork_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_embedded_artwork
    ADD CONSTRAINT item_embedded_artwork_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_entities item_entities_entity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_entities
    ADD CONSTRAINT item_entities_entity_id_fkey FOREIGN KEY (entity_id) REFERENCES catalog_entities(id);


--
-- Name: item_entities item_entities_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_entities
    ADD CONSTRAINT item_entities_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_extra_resources item_extra_resources_owner_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_extra_resources
    ADD CONSTRAINT item_extra_resources_owner_item_id_fkey FOREIGN KEY (owner_item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_extra_resources item_extra_resources_resource_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_extra_resources
    ADD CONSTRAINT item_extra_resources_resource_item_id_fkey FOREIGN KEY (resource_item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_images item_images_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_images
    ADD CONSTRAINT item_images_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_images item_images_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_images
    ADD CONSTRAINT item_images_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: item_intro_state item_intro_state_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_intro_state
    ADD CONSTRAINT item_intro_state_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_intro_state item_intro_state_last_edited_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_intro_state
    ADD CONSTRAINT item_intro_state_last_edited_by_fkey FOREIGN KEY (last_edited_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: item_metadata_state item_metadata_state_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_metadata_state
    ADD CONSTRAINT item_metadata_state_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_metadata_state item_metadata_state_last_edited_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_metadata_state
    ADD CONSTRAINT item_metadata_state_last_edited_by_fkey FOREIGN KEY (last_edited_by) REFERENCES users(id) ON DELETE SET NULL;


--
-- Name: item_owned_subtitles item_owned_subtitles_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_owned_subtitles
    ADD CONSTRAINT item_owned_subtitles_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_owned_subtitles item_owned_subtitles_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_owned_subtitles
    ADD CONSTRAINT item_owned_subtitles_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES media_operations(id) ON DELETE SET NULL;


--
-- Name: item_owned_subtitles item_owned_subtitles_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_owned_subtitles
    ADD CONSTRAINT item_owned_subtitles_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: item_provider_images item_provider_images_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_provider_images
    ADD CONSTRAINT item_provider_images_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_provider_sources item_provider_sources_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_provider_sources
    ADD CONSTRAINT item_provider_sources_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_subtitle_provider_sources item_subtitle_provider_sources_item_id_stream_index_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_subtitle_provider_sources
    ADD CONSTRAINT item_subtitle_provider_sources_item_id_stream_index_fkey FOREIGN KEY (item_id, stream_index) REFERENCES item_subtitles(item_id, stream_index) ON DELETE CASCADE;


--
-- Name: item_subtitles item_subtitles_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_subtitles
    ADD CONSTRAINT item_subtitles_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_subtitles item_subtitles_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_subtitles
    ADD CONSTRAINT item_subtitles_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: item_theme_resources item_theme_resources_owner_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_theme_resources
    ADD CONSTRAINT item_theme_resources_owner_item_id_fkey FOREIGN KEY (owner_item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: item_theme_resources item_theme_resources_resource_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY item_theme_resources
    ADD CONSTRAINT item_theme_resources_resource_item_id_fkey FOREIGN KEY (resource_item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: items items_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY items
    ADD CONSTRAINT items_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE CASCADE;


--
-- Name: items items_parent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY items
    ADD CONSTRAINT items_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: items items_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY items
    ADD CONSTRAINT items_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: library_roots library_roots_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY library_roots
    ADD CONSTRAINT library_roots_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE CASCADE;


--
-- Name: local_metadata_ingest local_metadata_ingest_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_metadata_ingest
    ADD CONSTRAINT local_metadata_ingest_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: local_metadata_ingest local_metadata_ingest_scan_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_metadata_ingest
    ADD CONSTRAINT local_metadata_ingest_scan_job_id_fkey FOREIGN KEY (scan_job_id) REFERENCES scan_jobs(id) ON DELETE CASCADE;


--
-- Name: local_nfo_recovery_sources local_nfo_recovery_sources_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_nfo_recovery_sources
    ADD CONSTRAINT local_nfo_recovery_sources_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: local_nfo_recovery_sources local_nfo_recovery_sources_scan_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_nfo_recovery_sources
    ADD CONSTRAINT local_nfo_recovery_sources_scan_job_id_fkey FOREIGN KEY (scan_job_id) REFERENCES scan_jobs(id) ON DELETE CASCADE;


--
-- Name: local_nfo_recovery_work local_nfo_recovery_work_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY local_nfo_recovery_work
    ADD CONSTRAINT local_nfo_recovery_work_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: media_collection_entries media_collection_entries_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_entries
    ADD CONSTRAINT media_collection_entries_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES media_collections(item_id) ON DELETE CASCADE;


--
-- Name: media_collection_entries media_collection_entries_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_entries
    ADD CONSTRAINT media_collection_entries_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: media_collection_shares media_collection_shares_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_shares
    ADD CONSTRAINT media_collection_shares_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES media_collections(item_id) ON DELETE CASCADE;


--
-- Name: media_collection_shares media_collection_shares_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collection_shares
    ADD CONSTRAINT media_collection_shares_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: media_collections media_collections_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collections
    ADD CONSTRAINT media_collections_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: media_collections media_collections_owner_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_collections
    ADD CONSTRAINT media_collections_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: media_deletion_operations media_deletion_operations_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_deletion_operations
    ADD CONSTRAINT media_deletion_operations_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE RESTRICT;


--
-- Name: media_deletion_operations media_deletion_operations_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_deletion_operations
    ADD CONSTRAINT media_deletion_operations_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE RESTRICT;


--
-- Name: media_operation_cues media_operation_cues_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operation_cues
    ADD CONSTRAINT media_operation_cues_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES media_operations(id) ON DELETE CASCADE;


--
-- Name: media_operations media_operations_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operations
    ADD CONSTRAINT media_operations_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE SET NULL;


--
-- Name: media_operations media_operations_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operations
    ADD CONSTRAINT media_operations_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE SET NULL;


--
-- Name: media_operations media_operations_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY media_operations
    ADD CONSTRAINT media_operations_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE SET NULL;


--
-- Name: notification_deliveries notification_deliveries_registration_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_deliveries
    ADD CONSTRAINT notification_deliveries_registration_id_fkey FOREIGN KEY (registration_id) REFERENCES notification_registrations(id) ON DELETE CASCADE;


--
-- Name: notification_registrations notification_registrations_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_registrations
    ADD CONSTRAINT notification_registrations_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: notification_registrations notification_registrations_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_registrations
    ADD CONSTRAINT notification_registrations_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: notification_source_events notification_source_events_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY notification_source_events
    ADD CONSTRAINT notification_source_events_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: play_sessions play_sessions_application_client_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY play_sessions
    ADD CONSTRAINT play_sessions_application_client_id_fkey FOREIGN KEY (application_client_id) REFERENCES application_key_clients(id) ON DELETE CASCADE;


--
-- Name: play_sessions play_sessions_auth_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY play_sessions
    ADD CONSTRAINT play_sessions_auth_session_id_fkey FOREIGN KEY (auth_session_id) REFERENCES sessions(id) ON DELETE CASCADE;


--
-- Name: play_sessions play_sessions_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY play_sessions
    ADD CONSTRAINT play_sessions_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: play_sessions play_sessions_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY play_sessions
    ADD CONSTRAINT play_sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: scan_jobs scan_jobs_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY scan_jobs
    ADD CONSTRAINT scan_jobs_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE CASCADE;


--
-- Name: scan_jobs scan_jobs_task_child_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY scan_jobs
    ADD CONSTRAINT scan_jobs_task_child_id_fkey FOREIGN KEY (task_child_id) REFERENCES task_run_children(id) ON DELETE RESTRICT;


--
-- Name: scan_pending_targets scan_pending_targets_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY scan_pending_targets
    ADD CONSTRAINT scan_pending_targets_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE CASCADE;


--
-- Name: series_display_order_entries series_display_order_entries_series_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_order_entries
    ADD CONSTRAINT series_display_order_entries_series_id_fkey FOREIGN KEY (series_id) REFERENCES series_display_orders(series_id) ON DELETE CASCADE;


--
-- Name: series_display_orders series_display_orders_series_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_display_orders
    ADD CONSTRAINT series_display_orders_series_id_fkey FOREIGN KEY (series_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: series_episode_rosters series_episode_rosters_series_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY series_episode_rosters
    ADD CONSTRAINT series_episode_rosters_series_id_fkey FOREIGN KEY (series_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: sessions sessions_device_registry_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_device_registry_id_fkey FOREIGN KEY (device_registry_id) REFERENCES devices(id);


--
-- Name: sessions sessions_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: subtitle_timeline_queue subtitle_timeline_queue_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY subtitle_timeline_queue
    ADD CONSTRAINT subtitle_timeline_queue_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: task_event_library_scopes task_event_library_scopes_event_name_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_event_library_scopes
    ADD CONSTRAINT task_event_library_scopes_event_name_fkey FOREIGN KEY (event_name) REFERENCES task_system_events(name) ON DELETE CASCADE;


--
-- Name: task_event_library_scopes task_event_library_scopes_library_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_event_library_scopes
    ADD CONSTRAINT task_event_library_scopes_library_id_fkey FOREIGN KEY (library_id) REFERENCES libraries(id) ON DELETE CASCADE;


--
-- Name: task_event_scope_cursors task_event_scope_cursors_event_name_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_event_scope_cursors
    ADD CONSTRAINT task_event_scope_cursors_event_name_fkey FOREIGN KEY (event_name) REFERENCES task_system_events(name) ON DELETE CASCADE;


--
-- Name: task_occurrences task_occurrences_run_scope_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_occurrences
    ADD CONSTRAINT task_occurrences_run_scope_fkey FOREIGN KEY (run_id, task_id) REFERENCES task_runs(id, task_id) ON DELETE RESTRICT;


--
-- Name: task_occurrences task_occurrences_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_occurrences
    ADD CONSTRAINT task_occurrences_task_id_fkey FOREIGN KEY (task_id) REFERENCES task_definitions(id) ON DELETE RESTRICT;


--
-- Name: task_occurrences task_occurrences_trigger_scope_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_occurrences
    ADD CONSTRAINT task_occurrences_trigger_scope_fkey FOREIGN KEY (trigger_id, task_id, schedule_revision) REFERENCES task_triggers(id, task_id, schedule_revision) ON DELETE RESTRICT;


--
-- Name: task_run_children task_run_children_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_children
    ADD CONSTRAINT task_run_children_run_id_fkey FOREIGN KEY (run_id) REFERENCES task_runs(id) ON DELETE CASCADE;


--
-- Name: task_run_requests task_run_requests_run_id_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_requests
    ADD CONSTRAINT task_run_requests_run_id_task_id_fkey FOREIGN KEY (run_id, task_id) REFERENCES task_runs(id, task_id) ON DELETE CASCADE;


--
-- Name: task_run_requests task_run_requests_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_run_requests
    ADD CONSTRAINT task_run_requests_task_id_fkey FOREIGN KEY (task_id) REFERENCES task_definitions(id) ON DELETE RESTRICT;


--
-- Name: task_runs task_runs_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_runs
    ADD CONSTRAINT task_runs_task_id_fkey FOREIGN KEY (task_id) REFERENCES task_definitions(id) ON DELETE RESTRICT;


--
-- Name: task_runs task_runs_trigger_scope_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_runs
    ADD CONSTRAINT task_runs_trigger_scope_fkey FOREIGN KEY (trigger_id, task_id, trigger_revision) REFERENCES task_triggers(id, task_id, schedule_revision) ON DELETE RESTRICT;


--
-- Name: task_system_event_receipts task_system_event_receipts_run_id_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_system_event_receipts
    ADD CONSTRAINT task_system_event_receipts_run_id_task_id_fkey FOREIGN KEY (run_id, task_id) REFERENCES task_runs(id, task_id) ON DELETE RESTRICT;


--
-- Name: task_system_event_receipts task_system_event_receipts_system_event_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_system_event_receipts
    ADD CONSTRAINT task_system_event_receipts_system_event_fkey FOREIGN KEY (system_event) REFERENCES task_system_events(name) ON DELETE RESTRICT;


--
-- Name: task_system_event_receipts task_system_event_receipts_trigger_id_task_id_schedule_rev_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_system_event_receipts
    ADD CONSTRAINT task_system_event_receipts_trigger_id_task_id_schedule_rev_fkey FOREIGN KEY (trigger_id, task_id, schedule_revision) REFERENCES task_triggers(id, task_id, schedule_revision) ON DELETE RESTRICT;


--
-- Name: task_triggers task_triggers_task_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY task_triggers
    ADD CONSTRAINT task_triggers_task_id_fkey FOREIGN KEY (task_id) REFERENCES task_definitions(id) ON DELETE RESTRICT;


--
-- Name: theme_owner_ids theme_owner_ids_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY theme_owner_ids
    ADD CONSTRAINT theme_owner_ids_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: theme_reserved_paths theme_reserved_paths_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY theme_reserved_paths
    ADD CONSTRAINT theme_reserved_paths_root_id_fkey FOREIGN KEY (root_id) REFERENCES library_roots(id) ON DELETE CASCADE;


--
-- Name: user_activity user_activity_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_activity
    ADD CONSTRAINT user_activity_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: user_item_data user_item_data_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_item_data
    ADD CONSTRAINT user_item_data_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: user_item_data user_item_data_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_item_data
    ADD CONSTRAINT user_item_data_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: user_settings user_settings_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY user_settings
    ADD CONSTRAINT user_settings_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;


--
-- Name: video_seek_ingest video_seek_ingest_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY video_seek_ingest
    ADD CONSTRAINT video_seek_ingest_item_id_fkey FOREIGN KEY (item_id) REFERENCES items(id) ON DELETE CASCADE;


--
-- Name: video_seek_ingest video_seek_ingest_scan_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY video_seek_ingest
    ADD CONSTRAINT video_seek_ingest_scan_job_id_fkey FOREIGN KEY (scan_job_id) REFERENCES scan_jobs(id) ON DELETE CASCADE;


--
-- PostgreSQL database dump complete
--
--
--
-- Name: goby_rebuild_generated_sort_names(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION goby_rebuild_generated_sort_names() RETURNS TABLE(library_id text)
    LANGUAGE sql
    AS $$
    WITH words AS MATERIALIZED(SELECT sort_remove_words FROM managed_settings WHERE id=1),
    desired AS MATERIALIZED(
        SELECT ms.item_id,
            CASE WHEN i.type IN ('CollectionFolder','BoxSet','Playlist') THEN i.name ELSE COALESCE(ms.automatic->>'Name','') END AS automatic_name,
            CASE WHEN ms.automatic_sort_name_explicit THEN COALESCE(ms.automatic->>'SortName','')
                 ELSE goby_generated_sort_name(CASE WHEN i.type IN ('CollectionFolder','BoxSet','Playlist') THEN i.name ELSE ms.automatic->>'Name' END,words.sort_remove_words,
                    EXISTS(SELECT 1 FROM item_theme_resources role WHERE role.resource_item_id=i.id)
                    OR EXISTS(SELECT 1 FROM item_extra_resources role WHERE role.resource_item_id=i.id)) END AS generated,
            CASE WHEN i.type IN ('Movie','Series','Season','Episode','Audio','Video','MusicAlbum','MusicArtist','Folder')
                 THEN ms.overrides ELSE '{}'::jsonb END AS overrides,
            CASE WHEN i.type IN ('Movie','Series','Season','Episode','Audio','Video','MusicAlbum','MusicArtist','Folder')
                 THEN ms.locked_values ELSE '{}'::jsonb END AS locked
        FROM item_metadata_state ms JOIN items i ON i.id=ms.item_id CROSS JOIN words
    ), metadata_update AS (
        UPDATE item_metadata_state ms SET automatic=jsonb_set(jsonb_set(ms.automatic,'{Name}',to_jsonb(desired.automatic_name)),'{SortName}',to_jsonb(desired.generated)),
            revision=revision+1,updated_at=clock_timestamp()
        FROM desired WHERE ms.item_id=desired.item_id AND (ms.automatic->>'SortName' IS DISTINCT FROM desired.generated OR ms.automatic->>'Name' IS DISTINCT FROM desired.automatic_name)
        RETURNING ms.item_id
    ), item_update AS (
        UPDATE items i SET sort_name=CASE WHEN desired.overrides ? 'SortName' THEN COALESCE(desired.overrides->>'SortName','')
            WHEN desired.locked ? 'SortName' THEN COALESCE(desired.locked->>'SortName','') ELSE desired.generated END,
            updated_at=clock_timestamp()
        FROM desired WHERE i.id=desired.item_id AND i.sort_name IS DISTINCT FROM
            CASE WHEN desired.overrides ? 'SortName' THEN COALESCE(desired.overrides->>'SortName','')
            WHEN desired.locked ? 'SortName' THEN COALESCE(desired.locked->>'SortName','') ELSE desired.generated END
        RETURNING i.library_id
    ) SELECT DISTINCT library_id FROM item_update ORDER BY library_id;
$$;

-- Initial singleton and seed rows
--

INSERT INTO analysis_settings (id) VALUES (1);
INSERT INTO background_preview_settings (id) VALUES (1);
INSERT INTO backup_policy (id) VALUES (1);
INSERT INTO managed_settings (id) VALUES (1);
INSERT INTO notification_journal_state (id, sequence) VALUES (1, 0);
INSERT INTO notification_transport (id) VALUES (1);
INSERT INTO provider_configuration (id) VALUES (1);
INSERT INTO runtime_invalidation_epochs (id, auth_epoch, catalog_epoch) VALUES (1, 1, 1);
INSERT INTO server_policy_settings (id) VALUES (1);
INSERT INTO theme_owner_ids (id, item_id, virtual_root) OVERRIDING SYSTEM VALUE VALUES (1, NULL, true);
SELECT setval(pg_get_serial_sequence('theme_owner_ids', 'id'), 1, true);
SELECT setval(pg_get_serial_sequence('runtime_invalidation_epochs', 'auth_epoch'), 1, true);
SELECT setval(pg_get_serial_sequence('runtime_invalidation_epochs', 'catalog_epoch'), 1, true);

INSERT INTO task_system_events (name, sequence, lifecycle_key) VALUES
    ('ServerStarted', 0, ''),
    ('LibraryChanged', 0, ''),
    ('ConfigurationChanged', 0, ''),
    ('IntroAnalysisRequested', 0, ''),
    ('PreviewGenerationRequested', 0, ''),
    ('BackgroundPreviewGenerationRequested', 0, ''),
    ('AudioWaveformGenerationRequested', 0, ''),
    ('CreditsAnalysisRequested', 0, ''),
    ('SubtitleTimelineGenerationRequested', 0, ''),
    ('OnlineImagesRequested', 0, ''),
    ('LocalMetadataIngestRequested', 0, ''),
    ('OnlineMetadataIngestRequested', 0, ''),
    ('VideoSeekIngestRequested', 0, ''),
    ('DolbyVisionVerificationRequested', 0, ''),
    ('NFORecoveryRequested', 0, '');

INSERT INTO task_event_scope_cursors (event_name, global_sequence, scoped_sequence)
SELECT name, 0, 0 FROM task_system_events;
