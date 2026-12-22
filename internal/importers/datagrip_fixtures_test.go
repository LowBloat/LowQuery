package importers

// Fixtures ported from the Rust datagrip.rs tests.

const datagripProject = `<?xml version="1.0" encoding="UTF-8"?>
<project version="4">
  <component name="DataSourceManagerImpl" format="xml" multifile-model="true">
    <data-source source="LOCAL" name="erp@prod" group="Production/ERP" uuid="pg-1">
      <driver-ref>postgresql</driver-ref>
      <synchronize>true</synchronize>
      <jdbc-driver>org.postgresql.Driver</jdbc-driver>
      <jdbc-url>jdbc:postgresql://erp.internal:5433/erp?currentSchema=app&amp;sslmode=require</jdbc-url>
      <working-dir>$ProjectFileDir$</working-dir>
    </data-source>
    <data-source source="LOCAL" name="shop" read-only="true" uuid="my-1">
      <driver-ref>mysql.8</driver-ref>
      <jdbc-driver>com.mysql.cj.jdbc.Driver</jdbc-driver>
      <jdbc-url>jdbc:mysql://shop.internal:3306/shop</jdbc-url>
      <auto-commit>false</auto-commit>
      <driver-properties>
        <property name="useCursorFetch" value="true" />
        <property name="com.intellij.whatever" value="1" />
      </driver-properties>
    </data-source>
    <data-source source="LOCAL" name="aurora" uuid="my-2">
      <driver-ref>mysql_aurora_aws</driver-ref>
      <jdbc-url>jdbc:mysql:aws://aurora.example.com:3306/wallet</jdbc-url>
      <jdbc-additional-properties>
        <property name="com.intellij.clouds.kubernetes.db.enabled" value="true" />
      </jdbc-additional-properties>
    </data-source>
    <data-source source="LOCAL" name="maria" uuid="ma-1">
      <driver-ref>mariadb</driver-ref>
      <jdbc-url>jdbc:mariadb://maria.local/app</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="fin" group="Production" uuid="ms-1">
      <driver-ref>sqlserver.ms</driver-ref>
      <jdbc-url>jdbc:sqlserver://fin-sql\REPORTING;databaseName=Finance;encrypt=true;trustServerCertificate=true</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="legacy-ms" uuid="ms-2">
      <driver-ref>sqlserver.jtds</driver-ref>
      <jdbc-url>jdbc:jtds:sqlserver://old-sql:1433/Legacy;instance=SQLEXPRESS</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="azure-ad" uuid="ms-3">
      <driver-ref>azure.ms</driver-ref>
      <jdbc-url>jdbc:sqlserver://x.database.windows.net:1433;database=d;authentication=ActiveDirectoryInteractive</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="ora-sid" uuid="ora-1">
      <driver-ref>oracle.19</driver-ref>
      <jdbc-url>jdbc:oracle:thin:@erp-db:1521:ERPPRD</jdbc-url>
      <driver-properties>
        <property name="internal_logon" value="sysdba" />
      </driver-properties>
    </data-source>
    <data-source source="LOCAL" name="ora-svc" uuid="ora-2">
      <driver-ref>oracle</driver-ref>
      <jdbc-url>jdbc:oracle:thin:@//erp-db.internal:1522/erppdb</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="ora-tns" uuid="ora-3">
      <driver-ref>oracle</driver-ref>
      <jdbc-url>jdbc:oracle:thin:@ERPPRD?TNS_ADMIN=$USER_HOME$/tns</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="ora-desc" uuid="ora-4">
      <driver-ref>oracle</driver-ref>
      <jdbc-url>jdbc:oracle:thin:@(description=(address=(protocol=tcps)(port=1522)(host=adb.example.com))(connect_data=(service_name=svc_high)))</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="local.db" uuid="lite-1">
      <driver-ref>sqlite.xerial</driver-ref>
      <jdbc-url>jdbc:sqlite:$PROJECT_DIR$/data/app.db</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="cache" group="dev" uuid="redis-1">
      <driver-ref>redis</driver-ref>
      <jdbc-driver>jdbc.RedisDriver</jdbc-driver>
      <jdbc-url>jdbc:redis://cache.local:6380/2</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="warehouse" uuid="snow-1">
      <driver-ref>snowflake</driver-ref>
      <jdbc-url>jdbc:snowflake://acme.snowflakecomputing.com/?db=dw</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="no-url" uuid="x-1">
      <driver-ref>postgresql</driver-ref>
    </data-source>
    <data-source source="LOCAL" name="broken" uuid="x-2">
      <jdbc-url>jdbc:postgresql:</jdbc-url>
    </data-source>
  </component>
</project>`

const datagripLocal = `<?xml version="1.0" encoding="UTF-8"?>
<project version="4">
  <component name="dataSourceStorageLocal" created-in="DB-241.14494.150">
    <data-source name="erp@prod" uuid="pg-1">
      <database-info product="PostgreSQL" version="16.2" dbms="POSTGRES" exact-version="16.2" />
      <secret-storage>master_key</secret-storage>
      <user-name>erp_app</user-name>
      <ssh-properties>
        <enabled>true</enabled>
        <proxy-host>bastion.example.com</proxy-host>
        <proxy-port>22</proxy-port>
        <user>ops</user>
      </ssh-properties>
      <ssl-config use-ide-store="true">
        <ca-cert>$PROJECT_DIR$/certs/ca.pem</ca-cert>
        <client-cert>$PROJECT_DIR$/certs/client.pem</client-cert>
        <enabled>true</enabled>
        <mode>VERIFY_FULL</mode>
      </ssl-config>
    </data-source>
    <data-source name="shop" uuid="my-1">
      <secret-storage>forget</secret-storage>
      <user-name>shop</user-name>
      <ssl-config>
        <client-cert>/tmp/c.pem</client-cert>
        <enabled>false</enabled>
      </ssl-config>
    </data-source>
    <data-source name="fin" uuid="ms-1">
      <secret-storage>master_key</secret-storage>
      <auth-provider>ms-sso</auth-provider>
    </data-source>
    <data-source name="ora-sid" uuid="ora-1">
      <user-name>sys</user-name>
    </data-source>
    <data-source name="ora-svc" uuid="ora-2">
      <user-name>system as SYSOPER</user-name>
    </data-source>
    <data-source name="local.db" uuid="lite-1">
      <auth-provider>no-auth</auth-provider>
    </data-source>
    <data-source name="cache" uuid="redis-1">
      <user-name>default</user-name>
      <ssl-config><enabled>true</enabled></ssl-config>
    </data-source>
    <data-source name="warehouse" uuid="snow-1">
      <database-info product="Snowflake" version="8.40" />
    </data-source>
    <data-source name="aurora" uuid="my-2">
      <auth-provider>aws-iam</auth-provider>
    </data-source>
  </component>
</project>`
