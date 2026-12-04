package importers

// Fixtures ported from the Rust sqldeveloper.rs tests.

const sqldevJSON = `{"connections":[
{"info":{"role":"SYSDBA","SavePassword":"true","OracleConnectionType":"BASIC","PROXY_TYPE":"USER NAME","RaptorConnectionType":"Oracle","sid":"FREE","NAV_FOLDER":"OraDBA/cdbfree","customUrl":"jdbc:oracle:thin:@localhost:1526:FREE","oraDriverType":"thin","NoPasswordConnection":"TRUE","hostname":"localhost","password":"v2_ZmFrZQ==","driver":"oracle.jdbc.OracleDriver","subtype":"oraJDBC","port":"1526","OS_AUTHENTICATION":"false","IS_PROXY":"false","KERBEROS_AUTHENTICATION":"false","user":"sys","PROXY_USER_NAME":""},"name":"cdbfree CDB$ROOT","type":"jdbc"},
{"info":{"role":"","SavePassword":"false","OracleConnectionType":"BASIC","RaptorConnectionType":"Oracle","serviceName":"erppdb","Connection-Color-For-Editors":"-2350809","customUrl":"jdbc:oracle:thin:@//erp-db:1522/erppdb","hostname":"erp-db","port":"1522","OS_AUTHENTICATION":"false","IS_PROXY":"true","PROXY_USER_NAME":"app_proxy","KERBEROS_AUTHENTICATION":"true","user":"erp"},"name":"ERP","type":"jdbc"},
{"info":{"OracleConnectionType":"TNS","RaptorConnectionType":"Oracle","customUrl":"ERPPRD.WORLD","user":"app","OS_AUTHENTICATION":"true"},"name":"tns","type":"jdbc"},
{"info":{"OracleConnectionType":"ADVANCED","RaptorConnectionType":"Oracle","customUrl":"jdbc:oracle:thin:@(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=a)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=eam)))","user":"maximo"},"name":"advanced","type":"jdbc"},
{"info":{"OracleConnectionType":"ADVANCED","RaptorConnectionType":"Oracle","customUrl":"jdbc:oracle:thin:@db_high?TNS_ADMIN=/opt/wallet","user":"admin"},"name":"url-tns","type":"jdbc"},
{"info":{"OracleConnectionType":"LDAP","RaptorConnectionType":"Oracle","user":"x"},"name":"ldap","type":"jdbc"},
{"info":{"OracleConnectionType":"CLOUD_WALLET","RaptorConnectionType":"Oracle","user":"x"},"name":"cloud","type":"jdbc"},
{"info":{"RaptorConnectionType":"MySQL","customUrl":"jdbc:mysql://my.local:3307/shop","hostname":"my.local","port":"3307","user":"root","SavePassword":"true"},"name":"mysql","type":"jdbc"},
{"info":{"RaptorConnectionType":"SQLServer","customUrl":"jdbc:jtds:sqlserver://mssql.local:1433/Sales;instance=SQL2019","user":"sa"},"name":"mssql","type":"jdbc"},
{"info":{"RaptorConnectionType":"PostgreSQL","hostname":"pg.local","port":"5433","databaseName":"app","user":"app"},"name":"pg","type":"jdbc"},
{"info":{"RaptorConnectionType":"DB2","hostname":"db2.local","port":"50000","user":"x"},"name":"db2","type":"jdbc"},
{"info":{"RaptorConnectionType":"Sybase","hostname":"syb.local"},"name":"sybase","type":"jdbc"},
{"info":{"OracleConnectionType":"BASIC","RaptorConnectionType":"Oracle","hostname":"h"},"name":"no-target","type":"jdbc"},
{"info":{"OracleConnectionType":"BASIC"},"name":"ERP","type":"jdbc"},
{"name":"broken","info":"x"},
{"info":{"OracleConnectionType":"BASIC","sid":"X","hostname":"h","port":"x","role":"default"},"type":"jdbc","name":""}
]}`

const sqldevXML = `<?xml version = '1.0' encoding = 'UTF-8'?>
<References xmlns="http://xmlns.oracle.com/adf/jndi">
   <Reference name="SMDEV1" className="oracle.jdeveloper.db.adapter.DatabaseProvider" xmlns="">
      <Factory className="oracle.jdeveloper.db.adapter.DatabaseProviderFactory"/>
      <RefAddresses>
         <StringRefAddr addrType="OracleConnectionType"><Contents>TNS</Contents></StringRefAddr>
         <StringRefAddr addrType="user"><Contents>plateau</Contents></StringRefAddr>
         <StringRefAddr addrType="role"><Contents/></StringRefAddr>
         <StringRefAddr addrType="RaptorConnectionType"><Contents>Oracle</Contents></StringRefAddr>
         <StringRefAddr addrType="customUrl"><Contents>SMDEV1</Contents></StringRefAddr>
         <StringRefAddr addrType="SavePassword"><Contents>false</Contents></StringRefAddr>
      </RefAddresses>
   </Reference>
   <Reference name="Orcl" className="oracle.jdeveloper.db.adapter.DatabaseProvider" xmlns="">
      <RefAddresses>
         <StringRefAddr addrType="OracleConnectionType"><Contents>BASIC</Contents></StringRefAddr>
         <StringRefAddr addrType="sid"><Contents>ORCL</Contents></StringRefAddr>
         <StringRefAddr addrType="hostname"><Contents>db &amp; co</Contents></StringRefAddr>
         <StringRefAddr addrType="port"><Contents>1521</Contents></StringRefAddr>
         <StringRefAddr addrType="user"><Contents>matthew</Contents></StringRefAddr>
         <StringRefAddr addrType="role"><Contents>SYSOPER</Contents></StringRefAddr>
         <StringRefAddr addrType="password"><Contents>fake-encrypted</Contents></StringRefAddr>
         <StringRefAddr addrType="SavePassword"><Contents>true</Contents></StringRefAddr>
         <StringRefAddr addrType="RaptorConnectionType"><Contents>Oracle</Contents></StringRefAddr>
      </RefAddresses>
   </Reference>
</References>`
