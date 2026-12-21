package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

const (
	mysqlService = "fleetdm-mysql"
	mysqlServer  = "fleetdm-mysql.fleetdm.svc.cluster.local"
	mysqlUser    = "fleet_server"
	mysqlCAFile  = "/var/run/fleet-mysql-ca/ca.crt"
	mysqlLock    = "fleetdm.mysql.application-password"
)

type mysqlTarget struct {
	address string
	podUID  types.UID
}

func mysqlTLSConfig(path string) (*tls.Config, error) {
	pem, err := os.ReadFile(path)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("cannot load the Fleet MySQL serving CA")
	}
	return &tls.Config{RootCAs: roots, ServerName: mysqlServer, MinVersion: tls.VersionTLS12}, nil
}

func (w kubernetesWorkloads) mysqlEndpoint(ctx context.Context) (mysqlTarget, error) {
	var service corev1.Service
	if err := w.get(ctx, services, mysqlService, &service); err != nil || service.DeletionTimestamp != nil ||
		service.UID == "" || len(service.Spec.Selector) == 0 {
		return mysqlTarget{}, errors.New("could not verify the serving Fleet MySQL Service")
	}
	selector := labels.Set{discoveryv1.LabelServiceName: mysqlService}.AsSelector().String()
	var slices discoveryv1.EndpointSliceList
	if err := w.list(ctx, endpoints, selector, &slices); err != nil {
		return mysqlTarget{}, errors.New("could not read serving Fleet MySQL endpoints")
	}
	targets, err := readyDatastoreEndpoints(slices.Items, service.UID, "mysql")
	if err != nil {
		return mysqlTarget{}, err
	}
	var pod corev1.Pod
	if err := w.get(ctx, pods, mysqlService+"-0", &pod); err != nil {
		return mysqlTarget{}, errors.New("could not read the serving Fleet MySQL pod")
	}
	return primaryMySQLTarget(targets, &pod, service.Spec.Selector)
}

func primaryMySQLTarget(targets []datastoreEndpoint, pod *corev1.Pod, selector map[string]string) (mysqlTarget, error) {
	owner := metav1.GetControllerOf(pod)
	if pod.DeletionTimestamp != nil || pod.UID == "" || pod.Name != mysqlService+"-0" ||
		owner == nil || owner.Kind != "StatefulSet" || owner.Name != mysqlService || owner.UID == "" ||
		!labels.SelectorFromSet(selector).Matches(labels.Set(pod.Labels)) {
		return mysqlTarget{}, errors.New("could not confirm ownership of the Fleet MySQL pod")
	}
	var address string
	for _, target := range targets {
		if target.pod.UID != pod.UID || target.pod.Name != pod.Name || target.port != 3306 {
			return mysqlTarget{}, errors.New("serving Fleet MySQL endpoints do not identify one primary")
		}
		if target.address == pod.Status.PodIP {
			address = net.JoinHostPort(target.address, strconv.Itoa(int(target.port)))
		}
	}
	if address == "" {
		return mysqlTarget{}, errors.New("the Fleet MySQL pod does not back its Service")
	}
	return mysqlTarget{address: address, podUID: pod.UID}, nil
}

type mysqlSession struct {
	db            *sql.DB
	conn          *sql.Conn
	connect       func(string) (*sql.DB, error)
	confirmTarget func(context.Context) error
	serverID      string
	account       string
}

func (w kubernetesWorkloads) openMySQL(ctx context.Context, password string, tlsConfig *tls.Config) (mysqlRotationSession, error) {
	target, err := w.mysqlEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	connect := func(password string) (*sql.DB, error) {
		return mysqlConnection(target.address, password, tlsConfig)
	}
	confirm := func(ctx context.Context) error {
		current, err := w.mysqlEndpoint(ctx)
		if err != nil || current != target {
			return errors.New("the serving Fleet MySQL endpoint changed during rotation")
		}
		return nil
	}
	return lockMySQL(ctx, password, connect, confirm)
}

func mysqlConnection(address, password string, tlsConfig *tls.Config) (*sql.DB, error) {
	if tlsConfig == nil || tlsConfig.RootCAs == nil || tlsConfig.ServerName == "" || tlsConfig.InsecureSkipVerify {
		return nil, errors.New("Fleet MySQL rotation requires an authenticated TLS connection")
	}
	config := mysql.NewConfig()
	config.User, config.Passwd = mysqlUser, password
	config.Net, config.Addr = "tcp", address
	config.TLS = tlsConfig
	config.Timeout, config.ReadTimeout, config.WriteTimeout = 5*time.Second, 5*time.Second, 5*time.Second
	// MySQL's ALTER USER grammar does not accept server-prepared parameters.
	// Use the driver's quoted values in fixed statements with an explicit
	// connection charset and the default single-statement mode.
	config.InterpolateParams = true
	if err := config.Apply(mysql.Charset("utf8mb4", "utf8mb4_general_ci")); err != nil {
		return nil, errors.New("cannot set the Fleet MySQL connection charset")
	}
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return nil, errors.New("cannot configure the Fleet MySQL connection")
	}
	db := sql.OpenDB(connector)
	return db, nil
}

func lockMySQL(ctx context.Context, password string, connect func(string) (*sql.DB, error), confirm func(context.Context) error) (*mysqlSession, error) {
	db, err := connect(password)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, errors.New("cannot authenticate the active Fleet MySQL credential")
	}
	session := &mysqlSession{db: db, conn: conn, connect: connect, confirmTarget: confirm}
	session.serverID, session.account, err = mysqlIdentity(ctx, conn)
	if err != nil {
		session.close()
		return nil, errors.New("cannot verify the writable Fleet MySQL server and account")
	}
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 3)", mysqlLock).Scan(&acquired); err != nil ||
		!acquired.Valid || acquired.Int64 != 1 {
		session.close()
		return nil, errors.New("cannot acquire the Fleet MySQL rotation lock")
	}
	return session, nil
}

type mysqlIdentityReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func mysqlIdentity(ctx context.Context, reader mysqlIdentityReader) (string, string, error) {
	var server, account string
	var readOnly bool
	err := reader.QueryRowContext(ctx, "SELECT @@server_uuid, CURRENT_USER(), @@global.read_only OR @@global.super_read_only").Scan(&server, &account, &readOnly)
	if err != nil {
		return "", "", err
	}
	user, _, found := strings.Cut(account, "@")
	if server == "" || !found || user != mysqlUser || readOnly {
		return "", "", errors.New("Fleet MySQL connection did not reach its writable application account")
	}
	return server, account, nil
}

func (s *mysqlSession) accepts(ctx context.Context, password string) (bool, error) {
	db, err := s.connect(password)
	if err != nil {
		return false, err
	}
	defer func() { _ = db.Close() }()
	server, account, err := mysqlIdentity(ctx, db)
	if err != nil {
		var serverError *mysql.MySQLError
		if ctx.Err() == nil && errors.As(err, &serverError) && serverError.Number == 1045 {
			return false, s.confirmTarget(ctx)
		}
		return false, errors.New("could not establish a definitive Fleet MySQL authentication result")
	}
	if server != s.serverID || account != s.account {
		return false, errors.New("the Fleet MySQL server or account changed during rotation")
	}
	return true, s.confirmTarget(ctx)
}

func (s *mysqlSession) retain(ctx context.Context, current, successor string) error {
	if err := s.confirmTarget(ctx); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, "ALTER USER USER() IDENTIFIED BY ? REPLACE ? RETAIN CURRENT PASSWORD", successor, current); err != nil {
		return errors.New("could not confirm the Fleet MySQL password overlap")
	}
	return nil
}

func (s *mysqlSession) discard(ctx context.Context) error {
	if err := s.confirmTarget(ctx); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, "ALTER USER USER() DISCARD OLD PASSWORD"); err != nil {
		return errors.New("could not confirm Fleet MySQL predecessor retirement")
	}
	return nil
}

func (s *mysqlSession) close() {
	// Closing the dedicated pool also closes the underlying MySQL session
	// and releases its advisory lock, even if the request context was canceled.
	_ = s.conn.Close()
	_ = s.db.Close()
}
