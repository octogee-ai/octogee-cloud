package migration

const expressionsSQL = `WITH relations AS (
  SELECT c.* FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1)
  SELECT 'default' AS kind, r.relname, a.attname AS name, pg_catalog.pg_get_expr(d.adbin, d.adrelid) AS definition
    FROM relations r JOIN pg_catalog.pg_attrdef d ON d.adrelid = r.oid JOIN pg_catalog.pg_attribute a ON a.attrelid = r.oid AND a.attnum = d.adnum
  UNION ALL SELECT 'constraint', r.relname, c.conname, pg_catalog.pg_get_constraintdef(c.oid)
    FROM relations r JOIN pg_catalog.pg_constraint c ON c.conrelid = r.oid WHERE c.contype <> 'n'
  UNION ALL SELECT 'index', r.relname, i.relname, pg_catalog.pg_get_indexdef(x.indexrelid)
    FROM relations r JOIN pg_catalog.pg_index x ON x.indrelid = r.oid JOIN pg_catalog.pg_class i ON i.oid = x.indexrelid
  UNION ALL SELECT 'view', r.relname, r.relname, pg_catalog.pg_get_viewdef(r.oid)
    FROM relations r WHERE r.relkind = 'v'
  ORDER BY kind, relname, name`

const routinesSQL = `SELECT p.proname, pg_catalog.pg_get_function_arguments(p.oid) AS arguments,
  pg_catalog.pg_get_function_result(p.oid) AS result, l.lanname, p.provolatile, p.proisstrict,
  p.prosecdef, p.proparallel, p.proleakproof, p.proconfig, p.prosrc
  FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
  JOIN pg_catalog.pg_language l ON l.oid = p.prolang WHERE n.nspname = $1 ORDER BY p.proname`

const triggersSQL = `SELECT t.tgname, c.relname, pg_catalog.pg_get_triggerdef(t.oid) AS definition
  FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND NOT t.tgisinternal ORDER BY t.tgname`

const unsafeTypesSQL = `SELECT a.attname FROM pg_catalog.pg_attribute a
    JOIN pg_catalog.pg_class c ON c.oid = a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    JOIN pg_catalog.pg_type t ON t.oid = a.atttypid JOIN pg_catalog.pg_namespace tn ON tn.oid = t.typnamespace
    WHERE n.nspname = $1 AND c.relkind IN ('r', 'p', 'v') AND a.attnum > 0 AND NOT a.attisdropped
      AND tn.nspname <> 'pg_catalog' AND NOT (tn.nspname = 'public' AND t.typname = 'vector' AND EXISTS (
        SELECT 1 FROM pg_catalog.pg_depend d JOIN pg_catalog.pg_extension e ON e.oid = d.refobjid
        WHERE d.classid = 'pg_catalog.pg_type'::regclass AND d.objid = t.oid AND d.refclassid = 'pg_catalog.pg_extension'::regclass AND d.deptype = 'e' AND e.extname = 'vector'))
    LIMIT 1`

const viewsSQL = `SELECT 'view' AS kind, c.relname, c.relname AS name,
    pg_catalog.pg_get_viewdef(c.oid) AS definition FROM pg_catalog.pg_class c
    JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    JOIN pg_catalog.pg_rewrite w ON w.ev_class = c.oid
    WHERE n.nspname = $1 AND c.oid = ANY($2::oid[]) AND c.relkind = 'v' AND c.reloptions IS NULL
      AND w.rulename = '_RETURN' AND w.ev_type = '1' AND w.ev_enabled = 'O' AND w.is_instead
      AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_rewrite other WHERE other.ev_class = c.oid AND other.oid <> w.oid)
      AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_trigger t WHERE t.tgrelid = c.oid)
      AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d
        WHERE d.classid = 'pg_catalog.pg_rewrite'::regclass AND d.objid = w.oid
          AND NOT (d.refclassid = 'pg_catalog.pg_class'::regclass AND d.refobjid = c.oid
            AND d.refobjsubid = 0 AND d.deptype IN ('i', 'n')))`

const readOnlyRebuildGranteesSQL = `
    WITH namespace AS (
      SELECT oid, nspowner, nspacl
      FROM pg_catalog.pg_namespace
      WHERE nspname = $1
    ),
    relations AS (
      SELECT oid, relkind, relacl
      FROM pg_catalog.pg_class
      WHERE relnamespace = (SELECT oid FROM namespace)
    ),
    acl_entries AS (
      SELECT a.grantee AS oid, true AS from_object,
        (a.privilege_type <> 'USAGE' OR a.is_grantable) AS bad
      FROM namespace n, LATERAL pg_catalog.aclexplode(n.nspacl) a
      WHERE n.nspacl IS NOT NULL
      UNION ALL
      SELECT a.grantee AS oid, true AS from_object,
        (c.relkind NOT IN ('r', 'p', 'v') OR a.privilege_type <> 'SELECT' OR a.is_grantable) AS bad
      FROM relations c, LATERAL pg_catalog.aclexplode(c.relacl) a
      WHERE c.relacl IS NOT NULL
      UNION ALL
      SELECT a.grantee AS oid, false AS from_object, true AS bad
      FROM relations c
      JOIN pg_catalog.pg_attribute col ON col.attrelid = c.oid,
      LATERAL pg_catalog.aclexplode(col.attacl) a
      WHERE col.attacl IS NOT NULL
    ),
    grantee_summary AS (
      SELECT oid
      FROM acl_entries
      GROUP BY oid
      HAVING bool_or(from_object) AND NOT bool_or(bad)
    )
    SELECT r.rolname
    FROM namespace n
    JOIN grantee_summary g ON g.oid <> n.nspowner
    JOIN pg_catalog.pg_roles r ON r.oid = g.oid
      AND NOT r.rolcanlogin AND r.rolname ~ '^octogee_(shared|builder)_[0-9a-f]{24}$'
    ORDER BY r.rolname`

const unsafeObjectsSQL = `
    WITH namespace AS (SELECT oid, nspowner, nspacl FROM pg_catalog.pg_namespace WHERE nspname = $1),
    relations AS (SELECT c.* FROM pg_catalog.pg_class c JOIN namespace n ON n.oid = c.relnamespace)
    SELECT 'schema grants' AS reason FROM namespace n, LATERAL pg_catalog.aclexplode(n.nspacl) a WHERE a.grantee <> n.nspowner
    UNION ALL SELECT 'relation grants' FROM relations r, LATERAL pg_catalog.aclexplode(r.relacl) a WHERE a.grantee <> r.relowner
    UNION ALL SELECT 'column grants' FROM relations r JOIN pg_catalog.pg_attribute c ON c.attrelid = r.oid, LATERAL pg_catalog.aclexplode(c.attacl) a WHERE a.grantee <> r.relowner
    UNION ALL SELECT 'routine privileges' FROM pg_catalog.pg_proc p JOIN namespace n ON n.oid = p.pronamespace
      WHERE p.prosecdef OR p.prokind <> 'f' OR p.proowner <> n.nspowner
        OR EXISTS (SELECT 1 FROM pg_catalog.aclexplode(p.proacl) a WHERE a.grantee <> p.proowner AND (a.grantee <> 0 OR a.privilege_type <> 'EXECUTE' OR a.is_grantable))
    UNION ALL SELECT 'relation ownership or execution' FROM relations r JOIN namespace n ON n.oid = r.relnamespace
      WHERE r.relowner <> n.nspowner OR r.relrowsecurity OR r.relforcerowsecurity
        OR (r.relkind NOT IN ('r', 'S', 'i') AND NOT (
          r.relkind = 'v' AND r.oid = ANY($2::oid[])))
        OR EXISTS (SELECT 1 FROM pg_catalog.pg_inherits i WHERE i.inhrelid = r.oid OR i.inhparent = r.oid)
    UNION ALL SELECT 'rewrite rules' FROM pg_catalog.pg_rewrite w JOIN relations r ON r.oid = w.ev_class
      WHERE w.ev_class <> ALL($2::oid[])
    UNION ALL SELECT 'external trigger function' FROM pg_catalog.pg_trigger t JOIN relations r ON r.oid = t.tgrelid JOIN pg_catalog.pg_proc p ON p.oid = t.tgfoid
      WHERE NOT t.tgisinternal AND p.pronamespace <> r.relnamespace
    UNION ALL SELECT 'default grants' FROM pg_catalog.pg_default_acl d JOIN namespace n ON n.oid = d.defaclnamespace
    LIMIT 1`

const metadataTablesSQL = `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname IN ('schema_meta', 'openclaw_schema_meta') AND c.relkind = 'r'`

const metadataTypesSQL = `SELECT a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND ((c.relname = 'schema_meta' AND a.attname IN ('meta_key', 'role', 'agent_id')) OR (c.relname = 'openclaw_schema_meta' AND a.attname IN ('store', 'store_id'))) AND a.atttypid <> 'pg_catalog.text'::regtype`

const relationsSQL = `SELECT c.oid, c.relname, c.relkind::text, s.seqcache FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_sequence s ON s.seqrelid = c.oid WHERE n.nspname = $1 AND c.relkind IN ('r','p','S','v','m','f') ORDER BY c.relkind = 'S'`

const routineCostsSQL = `SELECT p.oid::regprocedure::text AS signature, p.procost FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1 AND p.prokind = 'f' ORDER BY p.oid`

const eraseCandidatesSQL = `
    WITH candidates AS (
      SELECT n.oid, n.nspname, r.rolname
      FROM pg_catalog.pg_namespace n
      JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
      WHERE r.rolname = $1
        OR (r.rolname ~ '^octogee_shared_[0-9a-f]{24}$' AND NOT r.rolcanlogin)
        OR ((r.rolname LIKE 'octogee_gateway_%' OR r.rolname LIKE 'octogee_unclaimed_%')
          AND r.oid IN (SELECT m.member FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles parent ON parent.oid = m.roleid WHERE parent.rolname = $1))
    ),
    meta_classes AS (
      SELECT c.relnamespace,
        count(*) = 2 AND bool_and(c.relkind = 'r' AND NOT c.relrowsecurity AND NOT c.relforcerowsecurity) AS meta_safe,
        count(*) FILTER (WHERE c.relname = 'schema_meta') = 1 AS has_schema_meta,
        bool_or(EXISTS (
          SELECT 1 FROM pg_catalog.pg_attribute a
          WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
            AND ((c.relname = 'schema_meta' AND a.attname IN ('meta_key', 'role', 'agent_id'))
              OR (c.relname = 'openclaw_schema_meta' AND a.attname IN ('store', 'store_id')))
            AND a.atttypid <> 'pg_catalog.text'::regtype
        )) AS bad_meta_type
      FROM pg_catalog.pg_class c
      JOIN candidates cand ON cand.oid = c.relnamespace
      WHERE c.relname IN ('schema_meta', 'openclaw_schema_meta')
      GROUP BY c.relnamespace
    )
    SELECT cand.nspname, cand.oid::text AS oid, cand.rolname,
      coalesce(mc.meta_safe, false) AS meta_safe,
      coalesce(mc.has_schema_meta, false) AS has_schema_meta,
      coalesce(mc.bad_meta_type, false) AS bad_meta_type
    FROM candidates cand
    LEFT JOIN meta_classes mc ON mc.relnamespace = cand.oid
    ORDER BY cand.nspname`

const eraseDependenciesSQL = `WITH RECURSIVE removed(classid, objid, objsubid) AS (
      SELECT 'pg_catalog.pg_namespace'::regclass::oid, $1::text::oid, 0
      UNION
      SELECT d.classid, d.objid, d.objsubid FROM pg_catalog.pg_depend d JOIN removed r
        ON d.refclassid = r.classid AND d.refobjid = r.objid AND (r.objsubid = 0 OR d.refobjsubid = r.objsubid)
    ), toast(oid) AS MATERIALIZED (
      SELECT c.reltoastrelid FROM removed r JOIN pg_catalog.pg_class c ON c.oid = r.objid
      WHERE r.classid = 'pg_catalog.pg_class'::regclass AND c.relnamespace = $1::text::oid AND c.reltoastrelid <> 0
    ), internal(oid) AS MATERIALIZED (
      SELECT oid FROM toast UNION SELECT x.indexrelid FROM toast t JOIN pg_catalog.pg_index x ON x.indrelid = t.oid
    )
    SELECT i.type, i.identity FROM removed r
    CROSS JOIN LATERAL pg_catalog.pg_identify_object(r.classid, r.objid, r.objsubid) i
    LEFT JOIN pg_catalog.pg_namespace owned_namespace ON owned_namespace.oid = CASE
      WHEN r.classid = 'pg_catalog.pg_trigger'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid WHERE t.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_attrdef'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_attrdef a JOIN pg_catalog.pg_class c ON c.oid = a.adrelid WHERE a.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_rewrite'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_rewrite w JOIN pg_catalog.pg_class c ON c.oid = w.ev_class WHERE w.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_constraint'::regclass THEN
        (SELECT c.connamespace FROM pg_catalog.pg_constraint c WHERE c.oid = r.objid)
    END
    WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend d WHERE d.dbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
      AND d.classid = r.classid AND d.objid = r.objid AND d.deptype = 'o'
      AND d.refobjid <> (SELECT nspowner FROM pg_catalog.pg_namespace WHERE oid = $1::text::oid))
    OR (NOT (r.classid = 'pg_catalog.pg_namespace'::regclass AND r.objid = $1::text::oid)
      AND (COALESCE(i.schema, owned_namespace.nspname) IS DISTINCT FROM $2)
      AND NOT (r.classid = 'pg_catalog.pg_class'::regclass AND r.objid IN (SELECT oid FROM internal)))
    LIMIT 1`

const ownerLoginsSQL = `WITH RECURSIVE members(oid) AS (
      SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $1
      UNION SELECT m.member FROM pg_catalog.pg_auth_members m JOIN members parent ON parent.oid = m.roleid
      WHERE m.member <> (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user))
      SELECT r.rolname FROM members m JOIN pg_catalog.pg_roles r ON r.oid = m.oid WHERE r.rolcanlogin ORDER BY r.rolname`
