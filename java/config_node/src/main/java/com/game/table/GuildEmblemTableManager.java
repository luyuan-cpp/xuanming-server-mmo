
package com.game.table;

import com.google.protobuf.util.JsonFormat;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ThreadLocalRandom;
import java.util.function.Predicate;

/**
 * Auto-generated config manager for GuildEmblem.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public class GuildEmblemTableManager {

    private static final GuildEmblemTableManager INSTANCE = new GuildEmblemTableManager();

    /**
     * Internal snapshot holding all parsed data and indices.
     * load() builds a new snapshot and swaps it in, replacing the old one.
     */
    private static class Snapshot {
        final GuildEmblemTableData data;
        final Map<Integer, GuildEmblemTable> kvData;





        Snapshot(GuildEmblemTableData data,
                 Map<Integer, GuildEmblemTable> kvData) {
            this.data = data;
            this.kvData = kvData;
        }
    }

    private Snapshot snapshot = new Snapshot(
            GuildEmblemTableData.getDefaultInstance(),
            Collections.emptyMap()
    );

    public static GuildEmblemTableManager getInstance() {
        return INSTANCE;
    }

    public void load(String configDir, boolean useBinary) throws Exception {
        GuildEmblemTableData.Builder builder = GuildEmblemTableData.newBuilder();
        if (useBinary) {
            byte[] raw = Files.readAllBytes(Path.of(configDir, "guildemblem.pb"));
            builder.mergeFrom(raw);
        } else {
            String json = Files.readString(Path.of(configDir, "guildemblem.json"));
            JsonFormat.parser().ignoringUnknownFields().merge(json, builder);
        }
        GuildEmblemTableData data = builder.build();

        Map<Integer, GuildEmblemTable> kvData = new HashMap<>(data.getDataCount());

        for (GuildEmblemTable row : data.getDataList()) {
            kvData.put(row.getId(), row);
        }

        this.snapshot = new Snapshot(data, kvData);
    }

    public GuildEmblemTableData findAll() {
        return snapshot.data;
    }

    /** 热更契约：返回的对象属于当前快照，调用方**只存 id**，不要长期持有引用。 */
    public GuildEmblemTable findById(int id) {
        return snapshot.kvData.get(id);
    }

    public Map<Integer, GuildEmblemTable> getKvData() {
        return Collections.unmodifiableMap(snapshot.kvData);
    }










    // ---- Exists ----

    public boolean exists(int id) {
        return snapshot.kvData.containsKey(id);
    }



    // ---- Count ----

    public int count() {
        return snapshot.kvData.size();
    }





    // ---- FindByIds (IN) ----

    public List<GuildEmblemTable> findByIds(List<Integer> ids) {
        Snapshot snap = this.snapshot;
        List<GuildEmblemTable> result = new ArrayList<>(ids.size());
        for (int id : ids) {
            GuildEmblemTable row = snap.kvData.get(id);
            if (row != null) { result.add(row); }
        }
        return result;
    }

    // ---- RandOne ----

    public GuildEmblemTable randOne() {
        Snapshot snap = this.snapshot;
        if (snap.data == null || snap.data.getDataCount() == 0) return null;
        int idx = ThreadLocalRandom.current().nextInt(snap.data.getDataCount());
        return snap.data.getData(idx);
    }

    // ---- Where / First ----

    public List<GuildEmblemTable> where(Predicate<GuildEmblemTable> pred) {
        Snapshot snap = this.snapshot;
        List<GuildEmblemTable> result = new ArrayList<>();
        for (GuildEmblemTable row : snap.data.getDataList()) {
            if (pred.test(row)) { result.add(row); }
        }
        return result;
    }

    public GuildEmblemTable first(Predicate<GuildEmblemTable> pred) {
        Snapshot snap = this.snapshot;
        for (GuildEmblemTable row : snap.data.getDataList()) {
            if (pred.test(row)) { return row; }
        }
        return null;
    }
}