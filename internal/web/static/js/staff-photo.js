// Фото карточки сотрудника: обрезаем до квадрата и уменьшаем в браузере (он же
// учитывает поворот снимка), на сервер уходит небольшой JPEG.
(function () {
    function finish(r) {
        return r.json().catch(function () { return {}; }).then(function (j) {
            if (!r.ok) throw new Error((j && j.error) || r.statusText);
            location.reload();
        });
    }
    document.addEventListener('change', function (e) {
        var input = e.target;
        if (!input.dataset || !input.dataset.photo || !input.files[0]) return;
        var url = URL.createObjectURL(input.files[0]);
        var img = new Image();
        img.onerror = function () { URL.revokeObjectURL(url); alert('Не удалось прочитать картинку'); };
        img.onload = function () {
            var side = Math.min(img.naturalWidth, img.naturalHeight), size = Math.min(side, 384);
            var c = document.createElement('canvas');
            c.width = c.height = size;
            var g = c.getContext('2d');
            g.fillStyle = '#fff';
            g.fillRect(0, 0, size, size);
            g.drawImage(img, (img.naturalWidth - side) / 2, (img.naturalHeight - side) / 2, side, side, 0, 0, size, size);
            URL.revokeObjectURL(url);
            c.toBlob(function (blob) {
                var fd = new FormData();
                fd.append('photo', blob, 'photo.jpg');
                fetch(input.dataset.photo, { method: 'POST', credentials: 'same-origin', body: fd })
                    .then(finish).catch(function (err) { alert(err.message); });
            }, 'image/jpeg', 0.9);
        };
        img.src = url;
    });
    document.addEventListener('click', function (e) {
        var b = e.target.closest('[data-photo-delete]');
        if (!b || !confirm('Удалить фото?')) return;
        fetch(b.dataset.photoDelete, { method: 'DELETE', credentials: 'same-origin' })
            .then(finish).catch(function (err) { alert(err.message); });
    });
})();
