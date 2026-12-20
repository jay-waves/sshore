# ExternalProject can rerun the patch step while reusing its Git checkout.
execute_process(COMMAND "${GIT}" apply --reverse --check "${PATCH}"
    RESULT_VARIABLE unapplied ERROR_QUIET)
if(unapplied)
    execute_process(COMMAND "${GIT}" apply "${PATCH}" COMMAND_ERROR_IS_FATAL ANY)
endif()
