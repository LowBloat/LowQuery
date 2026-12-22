package importers

// Fixtures ported from the Rust dbeaver.rs tests.

const dbeaverDataSources = `{
  "folders": {
    "Production": {},
    "Production/ERP": { "description": "ERP databases" }
  },
  "connection-types": {
    "dev": { "name": "Development", "color": "255,255,255", "auto-commit": true },
    "uat": { "name": "UAT", "color": "255,200,0", "auto-commit": true },
    "live": { "name": "Production 2", "color": "247,159,129", "confirm-execute": true }
  },
  "connections": {
    "postgres-jdbc-18c2f0a1b2c-6d1e4f": {
      "provider": "postgresql",
      "driver": "postgres-jdbc",
      "name": "Sales PG",
      "save-password": true,
      "folder": "Production/ERP",
      "configuration": {
        "host": "pg.internal",
        "port": "5433",
        "database": "sales",
        "url": "jdbc:postgresql://pg.internal:5433/sales",
        "configurationType": "MANUAL",
        "home": "",
        "type": "prod",
        "provider-properties": { "@dbeaver-show-non-default-db@": "true" },
        "auth-model": "native",
        "handlers": {
          "postgre_ssl": {
            "type": "CONFIG",
            "enabled": true,
            "save-password": false,
            "properties": { "sslMode": "verify-ca", "ssl.method": "CERTIFICATES", "ssl.ca.cert": "C:\\certs\\ca.pem" }
          },
          "ssh_tunnel": {
            "type": "TUNNEL",
            "enabled": true,
            "save-password": true,
            "properties": { "host": "bastion", "port": 22, "authType": "PASSWORD" }
          }
        },
        "bootstrap": { "initQueries": ["set search_path to app"] }
      }
    },
    "oracle_thin-1a2b": {
      "provider": "oracle",
      "driver": "oracle_thin",
      "name": "ERP SID",
      "save-password": true,
      "folder": "Production/ERP",
      "configuration": {
        "host": "erp-db",
        "port": "1521",
        "database": "ERPPRD",
        "url": "jdbc:oracle:thin:@erp-db:1521:ERPPRD",
        "configurationType": "MANUAL",
        "type": "dev",
        "provider-properties": {
          "@dbeaver-connection-type@": "BASIC",
          "@dbeaver-sid-service@": "SID"
        },
        "auth-model": "oracle_native"
      }
    },
    "oracle_thin-3c4d": {
      "provider": "oracle",
      "driver": "oracle_thin",
      "name": "ERP service as SYSDBA",
      "save-password": true,
      "configuration": {
        "host": "erp-db.internal",
        "port": "1522",
        "database": "erppdb",
        "configurationType": "MANUAL",
        "type": "uat",
        "provider-properties": {
          "@dbeaver-connection-type@": "BASIC",
          "@dbeaver-sid-service@": "SERVICE"
        },
        "auth-model": "oracle_native"
      }
    },
    "oracle_thin-5e6f": {
      "provider": "oracle",
      "driver": "oracle_thin",
      "name": "ERP TNS",
      "configuration": {
        "database": "ERP_TNS",
        "configurationType": "MANUAL",
        "type": "live",
        "provider-properties": {
          "@dbeaver-connection-type@": "TNS",
          "@dbeaver-tns-path@": "C:\\oracle\\network\\admin",
          "@dbeaver-internal-logon@": "SYSOPER"
        }
      }
    },
    "oracle_thin-7a8b": {
      "provider": "oracle",
      "driver": "oracle_thin",
      "name": "ERP custom",
      "configuration": {
        "url": "jdbc:oracle:thin:@(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=h)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=s)))",
        "configurationType": "MANUAL",
        "provider-properties": { "@dbeaver-connection-type@": "CUSTOM" },
        "user": "scott AS SYSDBA"
      }
    },
    "microsoft-9c0d": {
      "provider": "sqlserver",
      "driver": "microsoft",
      "name": "Finance",
      "save-password": false,
      "configuration": {
        "host": "fin-sql\\REPORTING",
        "port": "1433",
        "database": "Finance",
        "configurationType": "MANUAL",
        "color": "0,128,255",
        "auth-model": "sqlserver_windows",
        "properties": { "trustServerCertificate": "true", "encrypt": "true", "selectMethod": "cursor" }
      }
    },
    "mssql_jdbc_azure-1e2f": {
      "provider": "mssql",
      "driver": "mssql_jdbc_azure",
      "name": "Azure SQL",
      "save-password": true,
      "configuration": {
        "host": "corp.database.windows.net",
        "database": "app",
        "configurationType": "MANUAL",
        "type": "test",
        "auth-model": "sqlserver_ad_password"
      }
    },
    "jtds-3a4b": {
      "provider": "sqlserver",
      "driver": "jtds",
      "name": "Legacy jTDS URL",
      "configuration": {
        "url": "jdbc:jtds:sqlserver://old-sql:1500/Legacy;instance=SQLEXPRESS",
        "configurationType": "URL"
      }
    },
    "microsoft-5c6d": {
      "provider": "sqlserver",
      "driver": "microsoft",
      "name": "Generated URL",
      "configuration": {
        "url": "jdbc:sqlserver://;serverName=bi-sql\\OLAP;port=1500;databaseName=Cube",
        "configurationType": "URL"
      }
    },
    "mysql8-7e8f": {
      "provider": "mysql",
      "driver": "mysql8",
      "name": "Shop",
      "save-password": true,
      "read-only": true,
      "configuration": {
        "host": "shop-db",
        "port": "3307",
        "database": "shop",
        "configurationType": "MANUAL",
        "properties": { "allowPublicKeyRetrieval": "true" }
      }
    },
    "mariaDB-9a0b": {
      "provider": "mysql",
      "driver": "mariaDB",
      "name": "Maria",
      "configuration": {
        "host": "maria",
        "configurationType": "MANUAL",
        "handlers": {
          "mysql_ssl": {
            "type": "CONFIG",
            "enabled": true,
            "properties": { "ssl.require": true, "ssl.verify.server": true }
          }
        }
      }
    },
    "sqlite_jdbc-1c2d": {
      "provider": "sqlite",
      "driver": "sqlite_jdbc",
      "name": "",
      "configuration": {
        "database": "C:\\data\\app.db",
        "url": "jdbc:sqlite:C:\\data\\app.db",
        "configurationType": "MANUAL"
      }
    },
    "redis-3e4f": {
      "provider": "redis",
      "driver": "redis",
      "name": "Cache",
      "configuration": { "host": "cache", "database": "2", "configurationType": "MANUAL" }
    },
    "cassandra-2b3c": {
      "provider": "cassandra",
      "driver": "cassandra_jdbc",
      "name": "Events",
      "configuration": { "host": "n1, n2", "database": "events", "configurationType": "MANUAL" }
    },
    "cassandra-url-4d5e": {
      "provider": "generic",
      "driver": "18f0c2a1-cassandra-custom",
      "name": "Cassandra by URL",
      "configuration": {
        "url": "jdbc:cassandra://c1:9043,c2/shop?localdc=dc1",
        "configurationType": "URL"
      }
    },
    "com_clickhouse-6e7f": {
      "provider": "clickhouse",
      "driver": "com_clickhouse",
      "name": "Analytics",
      "configuration": {
        "host": "ch", "port": "8443", "database": "web", "configurationType": "MANUAL",
        "handlers": {
          "clickhouse-ssl": { "type": "CONFIG", "enabled": true, "properties": { "ssl.mode": "NONE" } }
        }
      }
    },
    "yandex_clickhouse-7f80": {
      "provider": "clickhouse",
      "driver": "yandex_clickhouse",
      "name": "Analytics by URL",
      "configuration": { "url": "jdbc:clickhouse://ch2?ssl=true", "configurationType": "URL" }
    },
    "db2_luw-5a6b": {
      "provider": "db2",
      "driver": "db2_luw",
      "name": "Mainframe",
      "configuration": { "host": "db2", "port": "50000", "database": "SAMPLE" }
    },
    "postgres-redshift-jdbc-7c8d": {
      "provider": "postgresql",
      "driver": "postgres-redshift-jdbc",
      "name": "Warehouse",
      "configuration": { "host": "wh", "port": "5439", "database": "dw" }
    },
    "h2_embedded-9e0f": {
      "provider": "generic",
      "driver": "h2_embedded_v2",
      "name": "Local H2",
      "configuration": { "url": "jdbc:h2:~/test", "configurationType": "MANUAL" }
    },
    "custom-pg-1a1a": {
      "provider": "generic",
      "driver": "18f0c2a1-custom",
      "name": "Custom PG driver",
      "configuration": { "url": "jdbc:postgresql://custom:6543/db", "configurationType": "URL" }
    },
    "postgres-jdbc-nohost": {
      "provider": "postgresql",
      "driver": "postgres-jdbc",
      "name": "No host",
      "configuration": { "host": "", "configurationType": "MANUAL" }
    }
  }
}`

const dbeaverCredentials = `{
  "postgres-jdbc-18c2f0a1b2c-6d1e4f": { "#connection": { "user": "sales_app", "password": "fake-pass-1" } },
  "oracle_thin-1a2b": { "#connection": { "user": "erp", "password": "fake-pass-2" } },
  "oracle_thin-3c4d": { "#connection": { "user": "sys", "password": "fake-pass-3", "oracle.logon-as": "sysdba" } },
  "mysql8-7e8f": { "#connection": { "user": "shop" } },
  "mssql_jdbc_azure-1e2f": { "#connection": { "user": "ana@corp.com", "password": "fake-pass-4" }, "network/ssh_tunnel": { "user": "tunnel", "password": "fake-pass-5" } }
}`
