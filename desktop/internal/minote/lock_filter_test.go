package minote

import "testing"

// 「全部笔记」在排除名单下必须少掉对应文件夹的行，
// 但每个文件夹自己的条数不受影响。
func TestNotesInFolderFilteredExcludesFolders(t *testing.T) {
	db, _ := seedDB(t)

	all, _, err := db.NotesInFolder("all", "", "modified", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("种子里应有 3 条笔记，得到 %d", len(all))
	}

	got, _, err := db.NotesInFolderFiltered("all", "", "modified", "desc", []string{"20"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("排除一个文件夹后应剩 2 条，得到 %d", len(got))
	}
	for _, m := range got {
		if m.FolderID == "20" {
			t.Fatal("被排除的文件夹不该出现")
		}
	}

	// 排除多个文件夹同样生效
	both, _, err := db.NotesInFolderFiltered("", "", "modified", "desc", []string{"10", "20"})
	if err != nil {
		t.Fatal(err)
	}
	if len(both) != 0 {
		t.Fatalf("全部排除后应为空，得到 %d", len(both))
	}
}

// 传了具体文件夹时以文件夹为准：排除名单只作用于「全部笔记」，
// 否则加锁文件夹自己那一列会变成永远空列表。
func TestNotesInFolderFilteredKeepsExplicitFolder(t *testing.T) {
	db, _ := seedDB(t)

	got, _, err := db.NotesInFolderFiltered("20", "", "modified", "desc", []string{"20"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("指定文件夹时不该被排除名单吃掉，得到 %d 条", len(got))
	}
}

// 搜索走的是同一个查询，排除名单同样要生效。
func TestNotesInFolderFilteredSearch(t *testing.T) {
	db, _ := seedDB(t)

	hit, _, err := db.NotesInFolderFiltered("all", "番茄", "modified", "desc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hit) != 1 {
		t.Fatalf("不排除时应命中 1 条，得到 %d", len(hit))
	}

	hit, _, err = db.NotesInFolderFiltered("all", "番茄", "modified", "desc", []string{"20"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hit) != 0 {
		t.Fatalf("排除后不该命中，得到 %d", len(hit))
	}
}

// 老入口 NotesInFolder 传 nil 应当保持原行为（老测试与老调用点都靠它）。
func TestNotesInFolderCompatibility(t *testing.T) {
	db, _ := seedDB(t)

	a, ta, err := db.NotesInFolder("all", "", "created", "asc")
	if err != nil {
		t.Fatal(err)
	}
	b, tb, err := db.NotesInFolderFiltered("all", "", "created", "asc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) || ta != tb {
		t.Fatalf("两个入口结果应一致：%d/%v vs %d/%v", len(a), ta, len(b), tb)
	}
}
