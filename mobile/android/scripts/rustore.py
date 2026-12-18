import os, time, base64, json, requests
from datetime import datetime, timezone
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding
E={}
for l in open(os.path.expanduser('~/.config/ddmail-android/rustore-api.env')):
    if '=' in l: k,v=l.rstrip('\n').split('=',1); E[k]=v
B='https://public-api.rustore.ru'
def tok():
    kid=E['RUSTORE_KEY_ID']; ts=datetime.now(timezone.utc).astimezone().isoformat(timespec='milliseconds')
    key=serialization.load_der_private_key(base64.b64decode(E['RUSTORE_PRIVATE_KEY']),None)
    sig=base64.b64encode(key.sign((kid+ts).encode(),padding.PKCS1v15(),hashes.SHA512())).decode()
    r=requests.post(B+'/public/auth/',json={'keyId':kid,'timestamp':ts,'signature':sig},timeout=20)
    j=r.json()
    if r.status_code!=200 or not j.get('body'): raise SystemExit(f'auth {r.status_code} {r.text[:300]}')
    return j['body']['jwe']
T=None
def H():
    global T; T=T or tok(); return {'Public-Token':T}
def get(p,**q): r=requests.get(B+p,headers=H(),params=q,timeout=30); return r.status_code, r.json()
def post(p,body=None,**q): r=requests.post(B+p,headers=H(),params=q,json=body,timeout=60); return r.status_code, r.json()
def patch(p,body): r=requests.patch(B+p,headers=H(),json=body,timeout=60); return r.status_code, r.json()

# Выпуск после модерации — всегда автоматический (решение владельца 2026-12-18):
# одобренная версия сразу становится доступна, ручной «Опубликовать» не нужен.
PUBLISH_TYPE='INSTANTLY'

def ok(s,j,what):
    if s!=200 or j.get('code')!='OK': raise SystemExit(f'{what}: {s} {json.dumps(j,ensure_ascii=False)[:500]}')
    return j.get('body')

def publish(pkg, apk, whats_new=None):
    """Черновик (новый или существующий) → режим INSTANTLY → APK → на модерацию."""
    s,j=get(f'/public/v1/application/{pkg}/version', page=0, size=20)
    drafts=[v for v in ok(s,j,'versions')['content'] if v.get('versionStatus')=='DRAFT']
    body={'publishType':PUBLISH_TYPE}
    if whats_new: body['whatsNew']=whats_new
    if drafts:
        vid=drafts[0]['versionId']; print(f'черновик {vid} уже есть — переводим в {PUBLISH_TYPE}')
        ok(*patch(f'/public/v1/application/{pkg}/version/{vid}',body),'patch draft')
    else:
        vid=ok(*post(f'/public/v1/application/{pkg}/version',body),'create draft'); print(f'черновик {vid} создан ({PUBLISH_TYPE})')
    with open(apk,'rb') as f:
        r=requests.post(B+f'/public/v1/application/{pkg}/version/{vid}/apk',headers=H(),
            params={'isMainApk':'true','servicesType':'Unknown'},files={'file':(os.path.basename(apk),f,'application/vnd.android.package-archive')},timeout=600)
    ok(r.status_code,r.json(),'upload apk'); print('APK загружен')
    ok(*post(f'/public/v1/application/{pkg}/version/{vid}/commit'),'commit'); print('отправлено на модерацию; после одобрения выйдет само')

if __name__=='__main__':
    import sys
    a=sys.argv[1:]
    if a[:1]==['publish'] and len(a) in (3,4):
        publish(a[1],a[2],a[3] if len(a)==4 else None)
    elif not a:
        s,j=get('/public/v1/application')
        print(s, json.dumps(j,ensure_ascii=False,indent=1)[:3000])
    else:
        raise SystemExit('rustore.py                         — список приложений\n'
                         'rustore.py publish <пакет> <apk> ["что нового"] — выложить, выпуск автоматически после модерации')
