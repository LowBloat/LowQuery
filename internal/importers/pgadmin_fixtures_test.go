package importers

// Fixtures ported from the Rust pgadmin.rs tests.

const pgadminSchema = `
CREATE TABLE version (name VARCHAR(32) NOT NULL PRIMARY KEY, value INTEGER NOT NULL);
CREATE TABLE servergroup (id INTEGER NOT NULL PRIMARY KEY, user_id INTEGER NOT NULL, name VARCHAR(128) NOT NULL);
CREATE TABLE server (
    id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, servergroup_id INTEGER NOT NULL,
    name VARCHAR(128) NOT NULL, host VARCHAR(128), port INTEGER, maintenance_db VARCHAR(64), username VARCHAR(64),
    comment VARCHAR(1024), password VARCHAR, role VARCHAR(64), discovery_id VARCHAR, db_res VARCHAR,
    bgcolor VARCHAR(10), fgcolor VARCHAR(10), service VARCHAR, use_ssh_tunnel INTEGER DEFAULT '0',
    tunnel_host VARCHAR, tunnel_port VARCHAR, tunnel_username VARCHAR, tunnel_authentication INTEGER DEFAULT '0',
    tunnel_identity_file VARCHAR, tunnel_password VARCHAR, save_password INTEGER DEFAULT '0', shared BOOLEAN,
    kerberos_conn BOOLEAN DEFAULT 'false', cloud_status INTEGER DEFAULT '0', passexec_cmd VARCHAR,
    passexec_expiration INTEGER, connection_params JSON, shared_username VARCHAR(64), prepare_threshold INTEGER,
    tunnel_keep_alive INTEGER DEFAULT '0', tags JSON, is_adhoc INTEGER DEFAULT '0', post_connection_sql VARCHAR,
    db_res_type VARCHAR(32) DEFAULT 'databases', tunnel_prompt_password INTEGER DEFAULT '0');
INSERT INTO version VALUES ('ConfigDB', 49);
INSERT INTO servergroup VALUES (1, 1, 'Servers'), (2, 1, 'Production');
INSERT INTO server (id, user_id, servergroup_id, name, host, port, maintenance_db, username, password, bgcolor,
    use_ssh_tunnel, tunnel_host, save_password, kerberos_conn, connection_params, is_adhoc)
VALUES
    (1, 1, 2, 'Billing', 'billing.internal', 5434, 'billing', 'bill', 'ENCRYPTED', '#16A34A', 0, NULL, 1, 0,
     '{"sslmode": "require", "connect_timeout": 10}', 0),
    (2, 1, 1, 'Dev', 'localhost', 5432, 'postgres', 'postgres', NULL, NULL, 1, 'jump.local', 0, 1,
     '{"sslmode": "prefer"}', 0),
    (3, 1, 1, 'Ad hoc', 'adhoc.local', 5432, 'postgres', 'x', NULL, NULL, 0, NULL, 0, 0, NULL, 1),
    (4, 1, 9, 'Odd', 'odd.local', 99999, NULL, NULL, NULL, 'blue', 0, NULL, 0, 0, 'not json', 0);
`

// pgadminServersJSON has PASSFILE where the pgpass path goes.
const pgadminServersJSON = `{
  "Servers": {
    "1": {
      "Name": "ERP production",
      "Group": "Production/ERP",
      "Host": "erp-db.internal",
      "Port": 5433,
      "MaintenanceDB": "erp",
      "Username": "erp_app",
      "Role": "erp_owner",
      "Comment": "main",
      "BGColor": "#DC2626",
      "FGColor": "#FFFFFF",
      "UseSSHTunnel": 1,
      "TunnelHost": "bastion.example.com",
      "TunnelPort": "22",
      "TunnelUsername": "ops",
      "TunnelAuthentication": 1,
      "TunnelIdentityFile": "/home/ana/.ssh/id_ed25519",
      "KerberosAuthentication": false,
      "ConnectionParameters": {
        "sslmode": "verify-full",
        "connect_timeout": 10,
        "sslrootcert": "/etc/ssl/erp-ca.pem",
        "passfile": "PASSFILE"
      },
      "Tags": [{"color": "#000", "text": "prod"}],
      "PostConnectionSQL": "set search_path to erp"
    },
    "2": {
      "Name": "Local",
      "Group": "Servers",
      "Host": "localhost",
      "Port": "5432",
      "MaintenanceDB": "postgres",
      "Username": "postgres",
      "SSLMode": "disable",
      "PassFile": "PASSFILE"
    },
    "3": {
      "Name": "From service",
      "Group": "Servers",
      "Port": 5432,
      "MaintenanceDB": "postgres",
      "Username": "x",
      "Service": "erp"
    },
    "4": {
      "Name": "Kerberos",
      "Group": "Servers",
      "Host": "a.example.com,b.example.com",
      "Port": 5432,
      "MaintenanceDB": "postgres",
      "Shared": true,
      "SharedUsername": "ana",
      "KerberosAuthentication": true,
      "PasswordExecCommand": "vault read pg",
      "ConnectionParameters": {"sslmode": "require", "sslcert": "/c.crt", "sslkey": "/c.key", "options": "-c statement_timeout=0"}
    },
    "5": "not an object"
  }
}`
