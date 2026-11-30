package ru.letotam.ddmail.api

/**
 * Задачи (VTODO) — только у сервера ddmail: внешних CalDAV-источников у
 * задач на клиенте нет. Отдельно от [PimApi], чтобы экран задач можно было
 * проверить на подменённом API. Ошибки — [ApiException].
 */
interface TaskApi {
    suspend fun tasks(includeCompleted: Boolean): List<TaskDto>
    /**
     * Галочка. Повторяющуюся задачу сервер не закрывает, а переносит на
     * следующий срок — тогда в ответе [TaskCompletion.advanced] и новый срок.
     */
    suspend fun setTaskCompleted(id: Long, completed: Boolean): TaskCompletion

    /** Коллекции пользователя; списки задач — с [CalendarDto.acceptsTasks]. */
    suspend fun calendars(): List<CalendarDto>

    /** Создаёт задачу; ответ — она же, как её отдаёт GET /tasks. */
    suspend fun createTask(req: TaskCreateRequest): TaskDto
    suspend fun patchTask(id: Long, req: TaskPatchRequest): TaskDto
    suspend fun deleteTask(id: Long)
}

/** Ответ на галочку (POST /tasks/{id}/completion). */
@kotlinx.serialization.Serializable
data class TaskCompletion(
    val completed: Boolean? = null,
    /** Повторяющаяся задача перенесена на следующий срок и осталась к выполнению. */
    val advanced: Boolean? = null,
    val due: Long? = null,
)
