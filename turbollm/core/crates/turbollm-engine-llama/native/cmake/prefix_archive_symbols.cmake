# Copies a static archive with every symbol it defines renamed to PREFIX<name>, references to them included, so that it
# links into one library beside another build of the same sources: the Adreno build of ggml-opencl beside the generic one.
# Symbols the archive only uses (ggml-base's, the OpenCL calls, the C++ runtime's) keep their names and resolve to the
# library's single copy.
#   cmake -DNM=<llvm-nm> -DOBJCOPY=<llvm-objcopy> -DIN=<archive> -DOUT=<archive> -DPREFIX=<prefix> -P prefix_archive_symbols.cmake

foreach(var IN ITEMS NM OBJCOPY IN OUT PREFIX)
    if(NOT DEFINED ${var} OR "${${var}}" STREQUAL "")
        message(FATAL_ERROR "prefix_archive_symbols: ${var} is not set")
    endif()
endforeach()

execute_process(
    COMMAND "${NM}" --defined-only --extern-only --format=just-symbols "${IN}"
    OUTPUT_VARIABLE listing
    RESULT_VARIABLE nm_result
    ERROR_VARIABLE nm_error)
if(NOT nm_result EQUAL 0)
    message(FATAL_ERROR "prefix_archive_symbols: ${NM} failed on ${IN}: ${nm_error}")
endif()

# The listing names each member ("ggml-opencl.cpp.o:") before its symbols; a symbol name never ends with a colon.
string(REPLACE "\n" ";" lines "${listing}")
set(names "")
foreach(line IN LISTS lines)
    string(STRIP "${line}" line)
    if(line STREQUAL "" OR line MATCHES ":$")
        continue()
    endif()
    list(APPEND names "${line}")
endforeach()
list(REMOVE_DUPLICATES names)
list(LENGTH names count)
if(count EQUAL 0)
    message(FATAL_ERROR "prefix_archive_symbols: ${IN} defines no symbols")
endif()

set(map "${OUT}.symbols")
list(TRANSFORM names REPLACE "^(.+)$" "\\1 ${PREFIX}\\1" OUTPUT_VARIABLE pairs)
list(JOIN pairs "\n" map_text)
file(WRITE "${map}" "${map_text}\n")

execute_process(
    COMMAND "${OBJCOPY}" "--redefine-syms=${map}" "${IN}" "${OUT}.tmp"
    RESULT_VARIABLE objcopy_result
    ERROR_VARIABLE objcopy_error)
if(NOT objcopy_result EQUAL 0)
    message(FATAL_ERROR "prefix_archive_symbols: ${OBJCOPY} failed on ${IN}: ${objcopy_error}")
endif()
file(RENAME "${OUT}.tmp" "${OUT}")
message(STATUS "prefix_archive_symbols: ${count} symbols of ${IN} renamed to ${PREFIX}*")
