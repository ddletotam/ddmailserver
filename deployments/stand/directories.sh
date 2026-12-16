#!/usr/bin/env bash
# Каталоги стенда для этапа 1 корпоративного плана (docs/corporate-plan.md):
#   Samba AD   — домен romashka.test, ldaps://ad.stand.localhost:1636
#   OpenLDAP   — lutik.test,          ldaps://ldap.stand.localhost:2636
# TLS — свой CA стенда; его PEM печатает `./directories.sh ca` (вставить
# в поле «Сертификат CA» каталога). Имена *.localhost резолвятся в 127.0.0.1.
#
#   ./directories.sh up     — поднять и наполнить (повторный запуск ничего не ломает)
#   ./directories.sh ca     — PEM CA стенда
#   ./directories.sh reset  — удалить контейнеры и данные каталогов
#
# Учётки (пароли только для стенда):
#   AD:   служебная CN=svc-ddmail,CN=Users,DC=romashka,DC=test / Svc-Pass-123
#         сотрудники ivanov (UPN ivanov@, mail ivan.ivanov@romashka.test), petrova,
#         sidorov (в группе Sales, вложенной в Mail Users; @romashka-group.test),
#         blocked (отключён), outsider (вне группы); пароль User-Pass-123
#         группа CN=Mail Users,CN=Users,DC=romashka,DC=test; порог блокировки 5
#   LDAP: служебная uid=svc-ddmail,dc=lutik,dc=test / Svc-Pass-123
#         kozlov (k.kozlov@lutik.test), belova (vera@lutik.test); пароль User-Pass-123
set -euo pipefail
tls="${XDG_CACHE_HOME:-$HOME/.cache}/builds/ddmail-stand/tls"
# Маленький портрет (JPEG 48×48, нарисован) для проверки фото из каталога.
photo='/9j/2wCEABsSFBcUERsXFhceHBsgKEIrKCUlKFE6PTBCYFVlZF9VXVtqeJmBanGQc1tdhbWGkJ6jq62rZ4C8ybqmx5moq6QBHB4eKCMoTisrTqRuXW6kpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpKSkpP/AABEIADAAMAMBIgACEQEDEQH/xAGiAAABBQEBAQEBAQAAAAAAAAAAAQIDBAUGBwgJCgsQAAIBAwMCBAMFBQQEAAABfQECAwAEEQUSITFBBhNRYQcicRQygZGhCCNCscEVUtHwJDNicoIJChYXGBkaJSYnKCkqNDU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6g4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2drh4uPk5ebn6Onq8fLz9PX29/j5+gEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoLEQACAQIEBAMEBwUEBAABAncAAQIDEQQFITEGEkFRB2FxEyIygQgUQpGhscEJIzNS8BVictEKFiQ04SXxFxgZGiYnKCkqNTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqCg4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2dri4+Tl5ufo6ery8/T19vf4+fr/2gAMAwEAAhEDEQA/AKtFFFegcQUVuWekRLFm5XfIe2SAvtxT7jSLd4iIV8uTsckj6GsvbRvY09nK1zAopzo0bsjDDKcEe9NrUzCiipI4JpV3RxO4zjKqTQB1akMoZSCCMgjvS1gWk2oWsZjS3dlzkBo2OPpTri61K4iMZt3QHrtjYEj0rk9k77nT7TQo3ZDXczKQQZGII781FUr288alnhkVR1JUgVFXUtjnYVvaD/x5v/10P8hWDW9oP/Hm/wD10P8AIVnW+Eun8RpUUUVyHSU9X/5B0v4fzFc3XSav/wAg6X8P5iubrqo/Cc9Xc//Z'
ad=ddmail-stand-ad
ldap=ddmail-stand-ldap

certs() {
	[ -f "$tls/ca.pem" ] && return 0
	mkdir -p "$tls"
	openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=ddmail stand CA" \
		-keyout "$tls/ca.key" -out "$tls/ca.pem" 2>/dev/null
	for h in ad ldap; do
		openssl req -newkey rsa:2048 -nodes -subj "/CN=$h.stand.localhost" \
			-keyout "$tls/$h.key" -out "$tls/$h.csr" 2>/dev/null
		printf 'subjectAltName=DNS:%s.stand.localhost\n' "$h" >"$tls/$h.ext"
		openssl x509 -req -in "$tls/$h.csr" -CA "$tls/ca.pem" -CAkey "$tls/ca.key" -CAcreateserial \
			-days 3650 -extfile "$tls/$h.ext" -out "$tls/$h.pem" 2>/dev/null
	done
	chmod 644 "$tls"/*.key
}

up_ad() {
	if [ -z "$(docker ps -aq -f name="^$ad$")" ]; then
		docker run -d --name "$ad" --privileged --hostname dc1 \
			-e REALM=ROMASHKA.TEST -e DOMAIN=ROMASHKA -e ADMIN_PASS='Stand-Admin-1' \
			-e DNS_FORWARDER=127.0.0.1 -e BIND_NETWORK_INTERFACES=false \
			-p 127.0.0.1:1636:636 diegogslomp/samba-ad-dc >/dev/null
	else
		docker start "$ad" >/dev/null
	fi
	# Samba готов, когда сгенерировал свой TLS-сертификат и слушает 636.
	wait_ad() {
		for _ in $(seq 120); do
			docker exec "$ad" sh -c 'test -f /usr/local/samba/private/tls/key.pem && (echo > /dev/tcp/127.0.0.1/636)' \
				>/dev/null 2>&1 && return 0
			sleep 1
		done
		echo "Samba AD не поднялся: docker logs $ad" >&2; return 1
	}
	wait_ad
	# Свой сертификат вместо самоподписанного Samba (имя — ad.stand.localhost).
	# Ключ Samba принимает только с владельцем root и правами 600.
	if ! docker exec "$ad" cat /usr/local/samba/private/tls/ca.pem 2>/dev/null | cmp -s - "$tls/ca.pem"; then
		docker cp "$tls/ad.pem" "$ad:/usr/local/samba/private/tls/cert.pem"
		docker cp "$tls/ad.key" "$ad:/usr/local/samba/private/tls/key.pem"
		docker cp "$tls/ca.pem" "$ad:/usr/local/samba/private/tls/ca.pem"
		docker exec "$ad" sh -c 'cd /usr/local/samba/private/tls && chown 0:0 cert.pem key.pem ca.pem && chmod 600 key.pem'
		docker restart "$ad" >/dev/null
		wait_ad
	fi
	local x="docker exec $ad samba-tool"
	if ! $x user show ivanov >/dev/null 2>&1; then
		$x ou create "OU=Staff,DC=romashka,DC=test" >/dev/null
		$x group add "Mail Users" >/dev/null
		$x group add "Sales" >/dev/null
		$x user create svc-ddmail 'Svc-Pass-123' >/dev/null
		local u l g s m
		for u in "ivanov:Ivan:Ivanov:ivan.ivanov@romashka.test" "petrova:Anna:Petrova:anna.petrova@romashka.test" \
			"sidorov:Petr:Sidorov:petr.sidorov@romashka-group.test" "blocked:Boris:Blokov:boris@romashka.test" \
			"outsider:Oleg:Outov:oleg@romashka.test"; do
			IFS=: read -r l g s m <<<"$u"
			$x user create "$l" 'User-Pass-123' --given-name="$g" --surname="$s" --mail-address="$m" \
				--userou=OU=Staff --job-title=Engineer --department=IT >/dev/null
		done
		$x group addmembers "Mail Users" ivanov,petrova,blocked,Sales >/dev/null
		$x group addmembers "Sales" sidorov >/dev/null
		$x user disable blocked >/dev/null
		$x domain passwordsettings set --account-lockout-threshold=5 >/dev/null
	fi
	# Карточки (этап 2): имя «Фамилия, Имя», телефоны, руководитель, фото.
	# Повторный запуск возвращает их к этим значениям.
	{
		card_ad "Ivan Ivanov" "Иванов, Иван" "Инженер" "ИТ" 101 "+7 900 000-00-01" "Anna Petrova" "$photo"
		card_ad "Anna Petrova" "Петрова, Анна" "Руководитель отдела" "ИТ" 100 "+7 900 000-00-02" "" ""
		card_ad "Petr Sidorov" "Сидоров, Пётр" "Менеджер" "Продажи" 200 "" "Oleg Outov" ""
	} | docker exec -i "$ad" /usr/local/samba/bin/ldbmodify -H /usr/local/samba/private/sam.ldb >/dev/null
}

# card_ad CN ФИО должность отдел телефон мобильный CN-руководителя фото(base64)
card_ad() {
	local base="OU=Staff,DC=romashka,DC=test"
	printf 'dn: CN=%s,%s\nchangetype: modify\n' "$1" "$base"
	attr() { # имя значение-в-base64; пустое значение удаляет атрибут
		printf 'replace: %s\n' "$1"
		[ -z "$2" ] || printf '%s:: %s\n' "$1" "$2"
		printf -- '-\n'
	}
	b64() { printf %s "$1" | base64 -w0; }
	attr displayName "$(b64 "$2")"
	attr title "$(b64 "$3")"
	attr department "$(b64 "$4")"
	attr telephoneNumber "$(b64 "$5")"
	attr mobile "$(b64 "$6")"
	attr manager "$(b64 "${7:+CN=$7,$base}")"
	attr thumbnailPhoto "$8"
	printf '\n'
}

up_ldap() {
	if [ -z "$(docker ps -aq -f name="^$ldap$")" ]; then
		docker run -d --name "$ldap" --hostname ldap.stand.localhost \
			-e LDAP_ORGANISATION=Lutik -e LDAP_DOMAIN=lutik.test -e LDAP_ADMIN_PASSWORD='Stand-Admin-1' \
			-e LDAP_TLS_VERIFY_CLIENT=never -e LDAP_TLS_CRT_FILENAME=ldap.pem -e LDAP_TLS_KEY_FILENAME=ldap.key \
			-e LDAP_TLS_CA_CRT_FILENAME=ca.pem \
			-v "$tls:/container/service/slapd/assets/certs" \
			-p 127.0.0.1:2636:636 -v ddmail-stand-ldap-data:/var/lib/ldap -v ddmail-stand-ldap-conf:/etc/ldap/slapd.d \
			osixia/openldap:1.5.0 --copy-service >/dev/null
	else
		docker start "$ldap" >/dev/null
	fi
	for _ in $(seq 60); do
		docker exec "$ldap" ldapwhoami -x -H ldap://localhost -D cn=admin,dc=lutik,dc=test -w Stand-Admin-1 >/dev/null 2>&1 && break
		sleep 1
	done
	# Служебной учётке — чтение каталога (по умолчанию читать может только admin).
	if ! docker exec "$ldap" ldapsearch -Q -Y EXTERNAL -H ldapi:/// -b "olcDatabase={1}mdb,cn=config" olcAccess 2>/dev/null |
		grep svc-ddmail >/dev/null; then
		docker exec -i "$ldap" ldapmodify -Q -Y EXTERNAL -H ldapi:/// >/dev/null <<'ACL'
dn: olcDatabase={1}mdb,cn=config
changetype: modify
add: olcAccess
olcAccess: {2}to * by dn.exact="uid=svc-ddmail,dc=lutik,dc=test" read by * break
ACL
	fi
	if ! docker exec "$ldap" ldapsearch -x -H ldap://localhost -D cn=admin,dc=lutik,dc=test -w Stand-Admin-1 \
		-b dc=lutik,dc=test "(uid=kozlov)" dn 2>/dev/null | grep "^dn:" >/dev/null; then
		docker exec -i "$ldap" ldapadd -x -H ldap://localhost -D cn=admin,dc=lutik,dc=test -w Stand-Admin-1 >/dev/null <<'EOF'
dn: ou=people,dc=lutik,dc=test
objectClass: organizationalUnit
ou: people

dn: uid=svc-ddmail,dc=lutik,dc=test
objectClass: inetOrgPerson
uid: svc-ddmail
cn: ddmail service
sn: service
userPassword: Svc-Pass-123

dn: uid=kozlov,ou=people,dc=lutik,dc=test
objectClass: inetOrgPerson
uid: kozlov
cn: Kirill Kozlov
sn: Kozlov
mail: k.kozlov@lutik.test
userPassword: User-Pass-123

dn: uid=belova,ou=people,dc=lutik,dc=test
objectClass: inetOrgPerson
uid: belova
cn: Vera Belova
sn: Belova
mail: vera@lutik.test
userPassword: User-Pass-123
EOF
	fi
	# Карточка (этап 2): DN руководителя записан в другом написании.
	docker exec -i "$ldap" ldapmodify -x -H ldap://localhost -D cn=admin,dc=lutik,dc=test -w Stand-Admin-1 >/dev/null <<EOF
dn: uid=kozlov,ou=people,dc=lutik,dc=test
changetype: modify
replace: title
title: Accountant
-
replace: ou
ou: Finance
-
replace: telephoneNumber
telephoneNumber: 301
-
replace: mobile
mobile: +7 900 000-00-03
-
replace: manager
manager: UID=belova, OU=People, DC=lutik, DC=test
-
replace: jpegPhoto
jpegPhoto:: $photo
EOF
}

case "${1:-}" in
up)    certs; up_ad; up_ldap; echo "каталоги стенда готовы: ldaps://ad.stand.localhost:1636, ldaps://ldap.stand.localhost:2636" ;;
ca)    certs; cat "$tls/ca.pem" ;;
reset) docker rm -fv "$ad" "$ldap" >/dev/null 2>&1 || true
       docker volume rm ddmail-stand-ad ddmail-stand-ldap-data ddmail-stand-ldap-conf >/dev/null 2>&1 || true ;;
*)     sed -n '2,22p' "$0"; exit 1 ;;
esac
